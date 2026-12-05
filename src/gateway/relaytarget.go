package gateway

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// What an intercom in the tunnel may reach besides a kiosk's admin port: the
// call port the kiosk names in its identity, and nothing on the gateway's
// host. A kiosk's call port need not be its admin port (Kiosk Satellite may
// listen on any free one), so the gateway asks the kiosk itself, as the
// intercom does before it calls.

const (
	// callPortKeep is how long a kiosk's call port is taken as known.
	callPortKeep = 10 * time.Minute
	// callPortAgain is how soon a kiosk is asked again when another port is
	// wanted: it may have started anew on another one.
	callPortAgain = 15 * time.Second
	// callPortWait and relayDialWait together stay below the 10 seconds an
	// intercom waits for its stream to open.
	callPortWait = 3 * time.Second
)

// hassioNet is the Supervisor's network for Home Assistant's containers: the
// Supervisor and the other apps listen there.
var hassioNet = &net.IPNet{IP: net.IPv4(172, 30, 32, 0).To4(), Mask: net.CIDRMask(23, 32)}

// internal is whether ip is in a network of containers on the host: the
// Supervisor's, or that of a bridge for containers, whose ends sit on the host.
// The network the kiosks are in (lan's) never counts, even when the LAN runs
// over a bridge whose name looks like one for containers, as br-lan.
func internal(ip, lan net.IP) bool {
	if hassioNet.Contains(ip) && (lan == nil || !hassioNet.Contains(lan)) {
		return true
	}
	ifs, err := net.Interfaces()
	if err != nil {
		return false
	}
	for _, i := range ifs {
		n := i.Name
		if n != "hassio" && !strings.HasPrefix(n, "docker") && !strings.HasPrefix(n, "br-") && !strings.HasPrefix(n, "veth") {
			continue
		}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			if p, ok := a.(*net.IPNet); ok && p.Contains(ip) && (lan == nil || !p.Contains(lan)) {
				return true
			}
		}
	}
	return false
}

var errLocalTarget = errors.New("an address of the gateway's host")

type callPort struct {
	port int
	at   time.Time
}

type targets struct {
	mu      sync.Mutex
	ports   map[string]callPort // by the kiosk's admin address
	client  *icClient
	asking  map[string]chan struct{}
	localOK bool // tests: kiosks on the loopback address
}

// SetLocalKiosks lets the intercoms reach kiosks on the gateway's own host,
// for tests whose kiosks listen on the loopback address.
func (r *Relay) SetLocalKiosks(ok bool) {
	r.targets.mu.Lock()
	r.targets.localOK = ok
	r.targets.mu.Unlock()
}

// isCallPort is whether addr's port is the call port of the kiosk whose admin
// port is admin, asking the kiosk unless it is known.
func (r *Relay) isCallPort(addr string, admin int) bool {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	p, err := strconv.Atoi(port)
	if err != nil {
		return false
	}
	key := net.JoinHostPort(host, strconv.Itoa(admin))
	tg := &r.targets
	for {
		tg.mu.Lock()
		known, ok := tg.ports[key]
		if ok && known.port == p && time.Since(known.at) < callPortKeep {
			tg.mu.Unlock()
			return true
		}
		if ok && time.Since(known.at) < callPortAgain {
			tg.mu.Unlock()
			return false
		}
		// One question at a time per kiosk; the others wait for its answer.
		if wait, busy := tg.asking[key]; busy {
			tg.mu.Unlock()
			<-wait
			tg.mu.Lock()
			known, ok = tg.ports[key]
			tg.mu.Unlock()
			return ok && known.port == p
		}
		if tg.client == nil {
			tg.client = newICClient("", "", "")
			// The question goes nowhere a stream may not.
			d := &net.Dialer{Timeout: callPortWait, Control: r.notLocal}
			tg.client.hc.Transport.(*http.Transport).DialContext = d.DialContext
			tg.ports = map[string]callPort{}
			tg.asking = map[string]chan struct{}{}
		}
		wait := make(chan struct{})
		tg.asking[key] = wait
		c := tg.client
		tg.mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), callPortWait)
		info, err := c.probe(ctx, host, admin)
		cancel()
		tg.mu.Lock()
		delete(tg.asking, key)
		if err == nil {
			tg.ports[key] = callPort{info.CallPort, time.Now()}
		}
		tg.mu.Unlock()
		close(wait)
		return err == nil && info.CallPort == p
	}
}

// notLocal is the dialer's check of the address it connects to: none of the
// gateway's host nor of the containers on it, so a kiosk named at such an address over mDNS or a name
// that resolves there opens nothing on the host. The gateway's own intercom
// ports are reached by its LAN address, which allowed checks before.
func (r *Relay) notLocal(network, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return errLocalTarget
	}
	lan := r.lanIP()
	if lan != nil && lan.Equal(ip) {
		return nil // allowed checked the port
	}
	r.targets.mu.Lock()
	localOK := r.targets.localOK
	r.targets.mu.Unlock()
	if ip.IsLoopback() && localOK {
		return nil
	}
	if ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() ||
		ip.IsLinkLocalUnicast() || ip.IsInterfaceLocalMulticast() || internal(ip, lan) {
		return errLocalTarget
	}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
				return errLocalTarget
			}
		}
	}
	return nil
}
