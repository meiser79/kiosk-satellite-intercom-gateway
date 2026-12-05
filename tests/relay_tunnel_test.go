package tests

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"ks-intercom-gateway/src/gateway"
)

// The relay's frame types, as docs/Relay.md and relay.go spell them.
const (
	tOpen   = 1
	tData   = 2
	tClose  = 3
	tOpened = 4
)

const relayKey = "relay-schluessel"

// echoKiosk stands in for a kiosk: a TCP listener that sends back what it gets.
func echoKiosk(t *testing.T) (string, int) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(c, c); c.Close() }()
		}
	}()
	a := l.Addr().(*net.TCPAddr)
	return a.IP.String(), a.Port
}

// relayGateway is a gateway whose only kiosk is the echo kiosk, behind a test
// server; it returns the tunnel's URL. The intercoms' ports are any free ones.
func relayGateway(t *testing.T, host string, port int) string {
	return relayGatewayPorts(t, host, port, 0, 0)
}

func relayGatewayPorts(t *testing.T, host string, port, min, max int) string {
	t.Helper()
	store, err := gateway.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update(gateway.Config{IntercomKey: relayKey, SIP: gateway.SIPConfig{Server: "pbx", RTPMin: 10000, RTPMax: 10100},
		Bridges: []gateway.Bridge{{Name: "Haus", Enabled: true, User: "200",
			Kiosks: []gateway.Kiosk{{Name: "Flur", Host: host, Port: port}}}}}); err != nil {
		t.Fatal(err)
	}
	mgr := gateway.NewManager(store, 0, 0)
	mgr.Relay().SetPorts(min, max)
	srv := httptest.NewServer(gateway.NewUI(store, mgr, &gateway.LogBuffer{}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http") + "/relay/tunnel"
}

// fakeIntercom is the app's side of the tunnel.
type fakeIntercom struct {
	t *testing.T
	c *websocket.Conn
}

func dialIntercom(t *testing.T, url, key string) (*fakeIntercom, map[string]any) {
	return dialIntercomAs(t, url, key, "intercom-1")
}

func dialIntercomAs(t *testing.T, url, key, id string) (*fakeIntercom, map[string]any) {
	t.Helper()
	c, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	hello := map[string]string{"type": "hello", "id": id, "name": "Pixel", "version": "test",
		"token": makeToken(key, "relay", id)}
	if err := c.WriteJSON(hello); err != nil {
		t.Fatal(err)
	}
	p := &fakeIntercom{t, c}
	return p, p.control()
}

func (p *fakeIntercom) control() map[string]any {
	p.t.Helper()
	_ = p.c.SetReadDeadline(time.Now().Add(5 * time.Second))
	kind, msg, err := p.c.ReadMessage()
	if err != nil {
		p.t.Fatal(err)
	}
	if kind != websocket.TextMessage {
		p.t.Fatalf("want a control message, got frame type %d", msg[0])
	}
	var m map[string]any
	if err := json.Unmarshal(msg, &m); err != nil {
		p.t.Fatal(err)
	}
	return m
}

func (p *fakeIntercom) send(kind byte, id uint32, payload string) {
	p.t.Helper()
	b := make([]byte, 5+len(payload))
	b[0] = kind
	binary.BigEndian.PutUint32(b[1:5], id)
	copy(b[5:], payload)
	if err := p.c.WriteMessage(websocket.BinaryMessage, b); err != nil {
		p.t.Fatal(err)
	}
}

func (p *fakeIntercom) frame() (byte, uint32, string) {
	p.t.Helper()
	_ = p.c.SetReadDeadline(time.Now().Add(10 * time.Second))
	kind, msg, err := p.c.ReadMessage()
	if err != nil {
		p.t.Fatal(err)
	}
	if kind != websocket.BinaryMessage || len(msg) < 5 {
		p.t.Fatalf("want a frame, got %q", msg)
	}
	return msg[0], binary.BigEndian.Uint32(msg[1:5]), string(msg[5:])
}

// An intercom with the right key gets the kiosk list and a working connection to
// a kiosk; bytes go there and back, and closing works both ways.
func TestRelayTunnel(t *testing.T) {
	host, port := echoKiosk(t)
	p, welcome := dialIntercom(t, relayGateway(t, host, port), relayKey)

	kiosks, _ := welcome["kiosks"].([]any)
	if welcome["type"] != "welcome" || len(kiosks) != 1 {
		t.Fatalf("welcome: %v", welcome)
	}
	if k := kiosks[0].(map[string]any); k["address"] != host || k["port"] != float64(port) || k["name"] != "Flur" {
		t.Fatalf("kiosk in the welcome: %v", k)
	}

	addr := net.JoinHostPort(host, strconv.Itoa(port))
	p.send(tOpen, 1, addr)
	if kind, id, _ := p.frame(); kind != tOpened || id != 1 {
		t.Fatalf("open: got frame %d for stream %d", kind, id)
	}
	p.send(tData, 1, "GET /api/intercom/identity")
	got := ""
	for got != "GET /api/intercom/identity" {
		kind, id, b := p.frame()
		if kind != tData || id != 1 {
			t.Fatalf("data: got frame %d for stream %d (%q so far)", kind, id, got)
		}
		got += b
	}
	p.send(tClose, 1, "")
	if kind, id, _ := p.frame(); kind != tClose || id != 1 {
		t.Fatalf("close: got frame %d for stream %d", kind, id)
	}

	// A second stream works after the first is gone.
	p.send(tOpen, 3, addr)
	if kind, id, _ := p.frame(); kind != tOpened || id != 3 {
		t.Fatalf("second open: got frame %d for stream %d", kind, id)
	}
}

// The gateway connects only to kiosks, and only on the intercom's odd ids.
func TestRelayRefusesOtherTargets(t *testing.T) {
	host, port := echoKiosk(t)
	p, _ := dialIntercom(t, relayGateway(t, host, port), relayKey)

	p.send(tOpen, 1, "127.0.0.2:22")
	if kind, id, why := p.frame(); kind != tClose || id != 1 || why != "not a kiosk" {
		t.Fatalf("other host: frame %d, stream %d, %q", kind, id, why)
	}
	p.send(tOpen, 2, net.JoinHostPort(host, strconv.Itoa(port)))
	if kind, id, why := p.frame(); kind != tClose || id != 2 || !strings.Contains(why, "odd") {
		t.Fatalf("even id: frame %d, stream %d, %q", kind, id, why)
	}
}

// An intercom with another key is refused and its tunnel closed.
func TestRelayWrongKey(t *testing.T) {
	host, port := echoKiosk(t)
	p, answer := dialIntercom(t, relayGateway(t, host, port), "falscher-schluessel")
	if answer["type"] != "error" {
		t.Fatalf("want an error, got %v", answer)
	}
	_ = p.c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, _, err := p.c.ReadMessage(); err == nil {
		t.Fatal("the tunnel stayed open")
	}
}

// The status lists the connected intercom.
func TestRelayStatus(t *testing.T) {
	host, port := echoKiosk(t)
	url := relayGateway(t, host, port)
	dialIntercom(t, url, relayKey)
	req, _ := http.NewRequest(http.MethodGet, "http"+strings.TrimSuffix(strings.TrimPrefix(url, "ws"), "/relay/tunnel")+"/api/relay", nil)
	res, err := http.DefaultClient.Do(asAdmin(req))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var intercoms []map[string]any
	if err := json.NewDecoder(res.Body).Decode(&intercoms); err != nil || len(intercoms) != 1 || intercoms[0]["name"] != "Pixel" {
		t.Fatalf("status: %v %v", intercoms, err)
	}
}

// The settings page shows the HA app's slug.
func TestRelayInfo(t *testing.T) {
	store, err := gateway.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr := gateway.NewManager(store, 0, 0)
	mgr.Relay().SetSlug("fbee05c1_ks_intercom_gateway")
	srv := httptest.NewServer(gateway.NewUI(store, mgr, &gateway.LogBuffer{}))
	t.Cleanup(srv.Close)
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/relay/info", nil)
	res, err := http.DefaultClient.Do(asAdmin(req))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var info map[string]string
	if err := json.NewDecoder(res.Body).Decode(&info); err != nil || info["slug"] != "fbee05c1_ks_intercom_gateway" {
		t.Fatalf("info: %v %v", info, err)
	}
}

// A kiosk that connects to the intercom's port gets through to the intercom: the
// gateway opens an even stream and, once the intercom has reached its server,
// carries the kiosk's bytes there and the answer back.
func TestRelayIncoming(t *testing.T) {
	host, port := echoKiosk(t)
	p, welcome := dialIntercom(t, relayGateway(t, host, port), relayKey)
	intercomPort, _ := welcome["port"].(float64)
	if intercomPort == 0 {
		t.Fatalf("no port in the welcome: %v", welcome)
	}

	kiosk, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(intercomPort))))
	if err != nil {
		t.Fatal(err)
	}
	defer kiosk.Close()
	if _, err := kiosk.Write([]byte("GET /api/intercom/identity")); err != nil {
		t.Fatal(err)
	}
	// The open names the kiosk's address, for the intercom to answer it by itself.
	kind, id, payload := p.frame()
	if kind != tOpen || id%2 != 0 || payload != "127.0.0.1" {
		t.Fatalf("want an open from 127.0.0.1 for an even stream, got frame %d, stream %d, %q", kind, id, payload)
	}
	p.send(tOpened, id, "")
	got := ""
	for got != "GET /api/intercom/identity" {
		kind, sid, b := p.frame()
		if kind != tData || sid != id {
			t.Fatalf("data: got frame %d for stream %d (%q so far)", kind, sid, got)
		}
		got += b
	}
	p.send(tData, id, "HTTP/1.1 200 OK")
	buf := make([]byte, 64)
	_ = kiosk.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, err := io.ReadAtLeast(kiosk, buf, len("HTTP/1.1 200 OK"))
	if err != nil || string(buf[:n]) != "HTTP/1.1 200 OK" {
		t.Fatalf("kiosk got %q, %v", buf[:n], err)
	}
	p.send(tClose, id, "")
	if _, err := kiosk.Read(buf); err != io.EOF {
		t.Fatalf("after the intercom's close the kiosk read: %v", err)
	}
}

// When the intercom cannot reach its server, the kiosk's connection is closed.
func TestRelayIncomingRefused(t *testing.T) {
	host, port := echoKiosk(t)
	p, welcome := dialIntercom(t, relayGateway(t, host, port), relayKey)
	intercomPort, _ := welcome["port"].(float64)
	kiosk, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(intercomPort))))
	if err != nil {
		t.Fatal(err)
	}
	defer kiosk.Close()
	kind, id, _ := p.frame()
	if kind != tOpen {
		t.Fatalf("want an open, got frame %d", kind)
	}
	p.send(tClose, id, "")
	_ = kiosk.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := kiosk.Read(make([]byte, 8)); err != io.EOF {
		t.Fatalf("the kiosk's connection stayed open: %v", err)
	}
}

// An intercom gets its port again when it reconnects; with one port in the range
// a second intercom gets none while the first holds it.
func TestRelayPorts(t *testing.T) {
	l, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	free := l.Addr().(*net.TCPAddr).Port
	l.Close()
	host, port := echoKiosk(t)
	url := relayGatewayPorts(t, host, port, free, free)

	p, welcome := dialIntercomAs(t, url, relayKey, "intercom-1")
	if welcome["port"] != float64(free) {
		t.Fatalf("first intercom: port %v, want %d", welcome["port"], free)
	}
	_, other := dialIntercomAs(t, url, relayKey, "intercom-2")
	if other["port"] != float64(0) {
		t.Fatalf("second intercom: port %v, want none", other["port"])
	}
	p.c.Close()
	_, again := dialIntercomAs(t, url, relayKey, "intercom-1")
	if again["port"] != float64(free) {
		t.Fatalf("reconnected intercom: port %v, want %d", again["port"], free)
	}
}

// A new port range in the settings reconnects an intercom whose port lies
// outside it, and the intercom gets a port from the new range.
func TestRelayPortRangeChange(t *testing.T) {
	host, port := echoKiosk(t)
	store, err := gateway.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	free := func() int {
		l, err := net.Listen("tcp", ":0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		return l.Addr().(*net.TCPAddr).Port
	}
	first, second := free(), free()
	cfg := gateway.Config{IntercomKey: relayKey, SIP: gateway.SIPConfig{Server: "pbx", RTPMin: 10000, RTPMax: 10100},
		Relay:   gateway.RelayConfig{PortMin: first, PortMax: first},
		Bridges: []gateway.Bridge{{Name: "Haus", Enabled: true, User: "200", Kiosks: []gateway.Kiosk{{Name: "Flur", Host: host, Port: port}}}}}
	if _, err := store.Update(cfg); err != nil {
		t.Fatal(err)
	}
	mgr := gateway.NewManager(store, 0, 0)
	srv := httptest.NewServer(gateway.NewUI(store, mgr, &gateway.LogBuffer{}))
	t.Cleanup(srv.Close)
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/relay/tunnel"

	p, welcome := dialIntercom(t, url, relayKey)
	if welcome["port"] != float64(first) {
		t.Fatalf("port %v, want %d", welcome["port"], first)
	}
	cfg.Relay = gateway.RelayConfig{PortMin: second, PortMax: second}
	saved, err := store.Update(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_ = mgr.Reload(saved)
	_ = p.c.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		if _, _, err := p.c.ReadMessage(); err != nil {
			break // closed by the gateway
		}
	}
	_, again := dialIntercom(t, url, relayKey)
	if again["port"] != float64(second) {
		t.Fatalf("after the change: port %v, want %d", again["port"], second)
	}
}

// An intercom that was on the network before is still listed there for a while;
// once in the tunnel it is not offered as a kiosk, to itself or to others.
func TestRelayLeavesTunnelIntercomsOut(t *testing.T) {
	host, port := echoKiosk(t)
	store, err := gateway.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update(gateway.Config{IntercomKey: relayKey, SIP: gateway.SIPConfig{Server: "pbx", RTPMin: 10000, RTPMax: 10100},
		Bridges: []gateway.Bridge{{Name: "Haus", Enabled: true, User: "200",
			Kiosks: []gateway.Kiosk{{Name: "Flur", Host: host, Port: port}}}}}); err != nil {
		t.Fatal(err)
	}
	mgr := gateway.NewManager(store, 0, 0)
	mgr.Relay().SetPorts(0, 0)
	d := gateway.NewDiscovery()
	mgr.SetDiscovery(d)
	d.HandlePacket(announcement("intercom-1", "Pixel", "192.168.1.30", 2324, 120), from("192.168.1.30"))
	d.HandlePacket(announcement("a1b2", "Küche", "192.168.1.50", 2324, 120), from("192.168.1.50"))
	srv := httptest.NewServer(gateway.NewUI(store, mgr, &gateway.LogBuffer{}))
	t.Cleanup(srv.Close)

	_, welcome := dialIntercom(t, "ws"+strings.TrimPrefix(srv.URL, "http")+"/relay/tunnel", relayKey)
	kiosks, _ := welcome["kiosks"].([]any)
	names := []string{}
	for _, k := range kiosks {
		names = append(names, k.(map[string]any)["name"].(string))
	}
	if strings.Join(names, ",") != "Flur,Küche" {
		t.Fatalf("kiosks offered: %v", names)
	}
}

// lockedLog collects the gateway's log lines in a test.
type lockedLog struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// The log says why a tunnel ended: closed by the intercom, or broken.
func TestRelayLogsWhyATunnelEnds(t *testing.T) {
	logs := &lockedLog{}
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	host, port := echoKiosk(t)
	url := relayGateway(t, host, port)
	wait := func(want string) {
		t.Helper()
		for until := time.Now().Add(5 * time.Second); time.Now().Before(until); time.Sleep(20 * time.Millisecond) {
			if strings.Contains(logs.String(), want) {
				return
			}
		}
		t.Fatalf("log lacks %q:\n%s", want, logs.String())
	}

	p, _ := dialIntercom(t, url, relayKey)
	_ = p.c.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "paused"))
	wait(`disconnected after 0s: the intercom closed the tunnel (paused)`)

	p, _ = dialIntercom(t, url, relayKey)
	p.c.UnderlyingConn().Close()
	wait(`: the connection broke without a close frame (1006)`)
}

// An intercom in the tunnel is a found kiosk at the gateway's address and its
// port, so bridges see it and call it there.
func TestRelayIntercomIsFound(t *testing.T) {
	store, err := gateway.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update(gateway.Config{IntercomKey: relayKey,
		SIP: gateway.SIPConfig{Server: "pbx", LocalIP: "127.0.0.1", RTPMin: 10000, RTPMax: 10100}}); err != nil {
		t.Fatal(err)
	}
	mgr := gateway.NewManager(store, 0, 0)
	mgr.Relay().SetPorts(0, 0)
	d := gateway.NewDiscovery()
	mgr.SetDiscovery(d)
	srv := httptest.NewServer(http.HandlerFunc(mgr.Relay().ServeHTTP))
	t.Cleanup(srv.Close)
	_, welcome := dialIntercom(t, "ws"+strings.TrimPrefix(srv.URL, "http"), relayKey)
	port := int(welcome["port"].(float64))
	k, ok := d.Lookup("intercom-1")
	if !ok || !k.Relay || k.Address != "127.0.0.1" || k.Port != port || k.Name != "Pixel" {
		t.Fatalf("lookup: %+v %v, port %d", k, ok, port)
	}
	if l := d.List(); len(l) != 1 || l[0].ID != "intercom-1" {
		t.Fatalf("list: %+v", l)
	}
	if ks := mgr.Relay().Kiosks(); len(ks) != 0 {
		t.Fatalf("the intercom got itself as a kiosk: %+v", ks)
	}
}

// An intercom answering a bridge's call reaches the gateway's own intercom port
// at its LAN address; other ports there stay closed.
func TestRelayReachesTheGateway(t *testing.T) {
	_, sig := echoKiosk(t) // stands in for the gateway's intercom listener
	store, err := gateway.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update(gateway.Config{IntercomKey: relayKey,
		SIP: gateway.SIPConfig{Server: "pbx", LocalIP: "127.0.0.1", RTPMin: 10000, RTPMax: 10100}}); err != nil {
		t.Fatal(err)
	}
	mgr := gateway.NewManager(store, sig, 0)
	mgr.Relay().SetPorts(0, 0)
	srv := httptest.NewServer(http.HandlerFunc(mgr.Relay().ServeHTTP))
	t.Cleanup(srv.Close)
	p, _ := dialIntercom(t, "ws"+strings.TrimPrefix(srv.URL, "http"), relayKey)

	p.send(tOpen, 1, net.JoinHostPort("127.0.0.1", strconv.Itoa(sig)))
	if kind, id, _ := p.frame(); kind != tOpened || id != 1 {
		t.Fatalf("gateway port: frame %d for stream %d", kind, id)
	}
	p.send(tOpen, 3, "127.0.0.1:22")
	if kind, id, why := p.frame(); kind != tClose || id != 3 || why != "not a kiosk" {
		t.Fatalf("other port: frame %d, stream %d, %q", kind, id, why)
	}
}

func TestRelayAnswersTheKeepalive(t *testing.T) {
	host, port := echoKiosk(t)
	p, _ := dialIntercom(t, relayGateway(t, host, port), relayKey)
	if err := p.c.WriteJSON(map[string]string{"type": "ping"}); err != nil {
		t.Fatal(err)
	}
	if m := p.control(); m["type"] != "pong" {
		t.Fatalf("answer to the keepalive: %v", m)
	}
}
