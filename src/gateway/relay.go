package gateway

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
)

// The relay (docs/Relay.md): an intercom away from home opens one WebSocket to
// /relay/tunnel through Home Assistant ingress and carries its TCP
// connections to the kiosks inside it. Text messages are JSON control
// messages; binary messages are frames of those connections:
//
//	type (1 byte) | stream id (4 bytes, big endian) | payload
//
//	open    intercom → gateway: connect to the "host:port" in the payload
//	opened  gateway → intercom: the connection is up
//	data    both ways: bytes of the connection
//	close   both ways: the connection is gone; the payload may give a reason
//	ack     both ways: how many bytes of the stream's data arrived so far,
//	        8 bytes, big endian
//
// The intercom numbers its streams odd. Even ids are the gateway's, for
// connections from a kiosk to the intercom's port P (relaymdns.go): an open
// from the gateway asks the intercom to connect to its own server and answer
// opened, or close when it cannot; its payload is the IP address the
// connection comes from.
//
// The first message must be the intercom's hello, signed with the intercom
// key: {"type":"hello","id","name","version","tls","token"}, the token
// issued for the call id "relay"; tls is whether the intercom's server uses
// TLS. The gateway answers {"type":"welcome","gateway","version","port",
// "kiosks"}, port being P, 0 when none was free, and sends
// {"type":"kiosks","kiosks"} when the list changes. The intercom's keepalive,
// {"type":"ping"}, is answered with {"type":"pong"}.
//
// A tunnel is resumed (relayresume.go): the welcome carries a "session"; a
// tunnel that breaks is kept for relayResume, and a hello with
// "resume":"<session>" and "got":{"<stream id>":bytes} takes it over,
// answered by a welcome with "resumed":true and the gateway's own got.

const (
	frameOpen   = 1
	frameData   = 2
	frameClose  = 3
	frameOpened = 4
	frameAck    = 5

	relayCallID     = "relay"
	relayHelloWait  = 10 * time.Second
	relayDialWait   = 6 * time.Second
	relayWriteWait  = 10 * time.Second
	relayMaxStreams = 64
	relayMaxMessage = 1 << 20
	relayChunk      = 32 << 10
	relayKioskEvery = 30 * time.Second
	relayOpenWait   = 10 * time.Second // for the intercom to connect to its server
	// relayIdle is how long a tunnel may stay silent. The Android app sends
	// its keepalive every 4 to 7 minutes, Doze may stretch that; an intercom gone
	// from the mobile network without a close is given up after this.
	relayIdle = 20 * time.Minute
	// relayStall is how long a kiosk may take nothing from its stream before
	// that stream alone is closed; the tunnel and the other streams go on.
	relayStall = 3 * time.Second
	// relayKioskBuffer is the send buffer toward a kiosk: some seconds of a
	// call's audio and video, so a kiosk that takes nothing is noticed soon.
	relayKioskBuffer = 128 << 10
	// relayAsk is how long an intercom heard on the home network has to
	// answer a ping through its tunnel. One that answers keeps the tunnel: it
	// takes the relay for a reason, e.g. its traffic goes over mobile data
	// while its Wi-Fi is still connected and announces it.
	relayAsk = 5 * time.Second
	// relayQueue is how many of the intercom's bytes may wait for one kiosk.
	relayQueue    = 4 << 20
	relayQueueLen = 4096 // and how many messages
	// relayResume is how long a broken tunnel keeps its port, its
	// announcement and its streams for the intercom to come back.
	relayResume = 30 * time.Second
	// relayAckEvery is after how many bytes of a stream an ack goes out at
	// the latest; relayAckTick sends one for what came since.
	relayAckEvery = 64 << 10
	relayAckTick  = time.Second
	// relayRetain is how many sent bytes not yet acknowledged a tunnel keeps
	// for resending; a stream that needs more is closed.
	relayRetain = 8 << 20

	RelayPortMin  = 2330 // the default range for the intercoms' ports
	RelayPortMax  = 2349
	relayMaxPorts = 1000
)

var intercomID = regexp.MustCompile(`^[A-Za-z0-9-]{1,48}$`)

// RelayKiosk is a kiosk as the relay tells an intercom about it.
type RelayKiosk struct {
	ID      string `json:"id,omitempty"`
	Name    string `json:"name"`
	Address string `json:"address"`
	Port    int    `json:"port"` // remote admin port
	TLS     bool   `json:"tls"`
}

// RelayIntercom is a connected intercom, for the status page.
type RelayIntercom struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Version string `json:"version"`
	User    string `json:"user"` // the Home Assistant user, from ingress
	Address string `json:"address"`
	Port    int    `json:"port"` // where the kiosks reach the intercom, 0 for nowhere
	Seconds int    `json:"seconds"`
	Streams int    `json:"streams"`
}

// Relay keeps the intercoms' tunnels.
type Relay struct {
	store *Store
	disc  func() *Discovery
	ver   Verifier

	kick chan struct{} // a kiosk asked over mDNS

	// say keeps the intercoms' announcements in order: a goodbye, sent after the
	// tunnel left intercoms, is never followed by a late announcement of it.
	say    sync.Mutex
	silent bool // the gateway said goodbye as it stops; nothing more is announced

	mu        sync.Mutex
	intercoms map[string]*tunnel
	portRange *[2]int        // set by tests; else the configuration's
	ports     map[string]int // the port each intercom had last
	used      map[int]bool
	slug      string        // the HA app's slug in Home Assistant
	selfPorts map[int]bool  // the gateway's own intercom ports, which an intercom answers a call at
	idle      time.Duration // how long a tunnel may be silent; relayIdle unless a test sets it
	ask       time.Duration // how long an intercom has to answer a ping; relayAsk unless a test sets it
	resume    time.Duration // how long a broken tunnel waits; relayResume unless a test sets it
	dialWait  time.Duration // how long connecting to a kiosk may take; relayDialWait unless a test sets it

	targets targets  // the kiosks' call ports and the host's own addresses (relaytarget.go)
	via     sync.Map // a stream's local address, as the gateway's servers see it, to its *tunnel

	linesSaid map[string]DiscoveredKiosk // the lines as last announced, for their goodbyes (lines.go); under say
}

// SetIdle sets how long a tunnel may stay silent before it is given up, for
// tests; 0 is the default.
func (r *Relay) SetIdle(d time.Duration) {
	r.mu.Lock()
	r.idle = d
	r.mu.Unlock()
}

// SetAsk sets how long an intercom heard on the home network has to answer a
// ping through its tunnel, for tests; 0 is the default.
func (r *Relay) SetAsk(d time.Duration) {
	r.mu.Lock()
	r.ask = d
	r.mu.Unlock()
}

// SetDialWait sets how long connecting to a kiosk may take, for tests; 0 is
// the default.
func (r *Relay) SetDialWait(d time.Duration) {
	r.mu.Lock()
	r.dialWait = d
	r.mu.Unlock()
}

func (r *Relay) dialTime() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.dialWait == 0 {
		return relayDialWait
	}
	return r.dialWait
}

func (r *Relay) askTime() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ask == 0 {
		return relayAsk
	}
	return r.ask
}

func (r *Relay) idleTime() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.idle == 0 {
		return relayIdle
	}
	return r.idle
}

func NewRelay(store *Store, disc func() *Discovery) *Relay {
	return &Relay{store: store, disc: disc, kick: make(chan struct{}, 1), intercoms: map[string]*tunnel{},
		ports: map[string]int{}, used: map[int]bool{}}
}

// Kiosks is what the intercoms may connect to: the kiosks heard over mDNS, those
// entered in a bridge, and the intercoms in the tunnel.
func (r *Relay) Kiosks() []RelayKiosk { return r.kiosksFor("") }

// kiosksFor is Kiosks as one intercom gets it: without itself. The other intercoms
// in the tunnel are there at the gateway's address and their port, as the
// kiosks reach them, so two intercoms away from home call each other too.
func (r *Relay) kiosksFor(self string) []RelayKiosk {
	out := []RelayKiosk{}
	seen := map[string]bool{}
	for _, k := range r.Relayed() {
		seen[k.ID] = true
		if k.ID != self {
			out = append(out, RelayKiosk{k.ID, k.Name, k.Address, k.Port, k.TLS})
		}
	}
	if d := r.disc(); d != nil {
		for _, k := range d.List() {
			// An intercom in the tunnel is not on the network, though it may still be
			// listed from before it left.
			if k.Relay || r.Announces(k.ID) || seen[k.ID] {
				continue
			}
			out = append(out, RelayKiosk{k.ID, k.Name, k.Address, k.Port, k.TLS})
			seen[k.ID] = true
			seen[net.JoinHostPort(k.Address, strconv.Itoa(k.Port))] = true
		}
	}
	for _, b := range r.store.Get().Bridges {
		for _, k := range b.Kiosks {
			// An intercom a bridge rings is in the tunnel now, not at the address it
			// was added with; it is listed there already, or it is the asker.
			if k.ID != "" && r.Announces(k.ID) {
				continue
			}
			port := k.Port
			if port == 0 {
				port = defaultAdmin
			}
			addr := net.JoinHostPort(k.Host, strconv.Itoa(port))
			if (k.ID != "" && seen[k.ID]) || seen[addr] {
				continue
			}
			seen[addr] = true
			out = append(out, RelayKiosk{ID: k.ID, Name: k.Name, Address: k.Host, Port: port})
		}
	}
	for _, k := range r.lineKiosks() {
		out = append(out, RelayKiosk{k.ID, k.Name, k.Address, k.Port, false})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		if out[i].ID != out[j].ID {
			return out[i].ID < out[j].ID
		}
		return out[i].Address+":"+strconv.Itoa(out[i].Port) < out[j].Address+":"+strconv.Itoa(out[j].Port)
	})
	return out
}

// allowed is whether the intercom self may connect to addr. On a kiosk that
// is its admin port; another port only once the kiosk names it as its call
// port, which dial asks for: then askAt is the admin port to ask at, else 0.
// On the gateway's own address only its intercom ports and another
// intercom's port.
func (r *Relay) allowed(addr, self string) (askAt int, ok bool) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return 0, false
	}
	p, err := strconv.Atoi(port)
	if err != nil || p <= 0 || p > 65535 {
		return 0, false
	}
	if ip := r.lanIP(); ip != nil && ip.String() == host {
		// A bridge calling the intercom gives the gateway's own address for the
		// answer, the hangup and the rest of the call's signals.
		if r.selfPorts[p] || r.linePort(p) {
			return 0, true
		}
		// Not any other port: Home Assistant and its apps listen there too.
		for _, k := range r.Relayed() {
			if k.Port == p && k.ID != self {
				return 0, true
			}
		}
		return 0, false
	}
	admin := 0
	for _, k := range r.kiosksFor(self) {
		if k.Address != host {
			continue
		}
		if k.Port == p {
			return 0, true
		}
		admin = k.Port
	}
	return admin, admin != 0
}

// Intercoms lists the connected intercoms.
func (r *Relay) Intercoms() []RelayIntercom {
	r.mu.Lock()
	ts := make([]*tunnel, 0, len(r.intercoms))
	for _, t := range r.intercoms {
		ts = append(ts, t)
	}
	r.mu.Unlock()
	out := []RelayIntercom{}
	for _, t := range ts {
		t.mu.Lock()
		n, port := len(t.streams), t.port
		t.mu.Unlock()
		out = append(out, RelayIntercom{t.id, t.name, t.version, t.user, t.addr, port,
			int(time.Since(t.since).Seconds()), n})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// add takes an intercom's tunnel. A tunnel the intercom had before is closed, and
// add waits for it to give back its port.
func (r *Relay) add(t *tunnel) {
	r.mu.Lock()
	old := r.intercoms[t.id]
	r.intercoms[t.id] = t
	r.mu.Unlock()
	if old != nil {
		log.Printf("relay: intercom %q connected again, closing its old tunnel", t.name)
		old.end("the intercom connected again")
		select {
		case <-old.finished:
		case <-time.After(3 * time.Second):
		}
	}
}

// kickOthers tells the other intercoms at once that t came or went, rather than
// with their next look at the list.
func (r *Relay) kickOthers(t *tunnel) {
	for _, o := range r.tunnels() {
		if o == t {
			continue
		}
		select {
		case o.kick <- struct{}{}:
		default:
		}
	}
}

func (r *Relay) remove(t *tunnel) {
	r.mu.Lock()
	if r.intercoms[t.id] == t {
		delete(r.intercoms, t.id)
	}
	r.mu.Unlock()
}

// ServeHTTP takes an intercom's tunnel at /relay/tunnel.
func (r *Relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	conn, err := up.Upgrade(w, req, nil)
	if err != nil {
		log.Printf("relay: %v", err)
		return
	}
	conn.SetReadLimit(relayMaxMessage)
	addr := req.Header.Get("X-Real-Ip")
	if addr == "" {
		addr, _, _ = net.SplitHostPort(req.RemoteAddr)
	}
	t := &tunnel{relay: r, conn: conn, user: req.Header.Get("X-Remote-User-Name"), addr: addr,
		streams: map[uint32]*stream{}, since: time.Now(), finished: make(chan struct{}),
		kick: make(chan struct{}, 1), pong: make(chan struct{}, 1), stop: make(chan struct{}),
		wake: make(chan struct{}, 1)}
	defer close(t.finished)
	h, err := t.hello()
	if err != nil {
		log.Printf("relay: tunnel from %s refused: %v", addr, err)
		_ = t.sendJSON(map[string]string{"type": "error", "message": err.Error()})
		conn.Close()
		return
	}
	if h.Resume != "" {
		if old := r.resumable(t.id, h.Resume); old != nil && old.offer(&resumeReq{conn: conn, got: h.got(), addr: addr}) {
			return // the old tunnel goes on with this connection
		}
		log.Printf("relay: intercom %q asked to resume a tunnel that is gone, opening a new one", h.Name)
	}
	t.session = newSession()
	r.add(t)
	ln, port := r.listen(t.id)
	t.mu.Lock()
	t.ln, t.port = ln, port
	t.mu.Unlock()
	if t.ln == nil {
		log.Printf("relay: no free port for intercom %q, kiosks cannot call it", t.name)
	}
	log.Printf("relay: intercom %q (%s) connected for HA user %q from %s, port %d", t.name, t.id, t.user, addr, t.port)
	r.kickOthers(t)
	t.run()
	t.over()
	r.remove(t)
	r.kickOthers(t)
	if t.ln != nil {
		t.ln.Close()
		r.release(t.port)
		r.announce(t, 0)
	}
	log.Printf("relay: intercom %q disconnected after %s: %s", t.name, time.Since(t.since).Round(time.Second), t.reason())
}

// ---- one intercom's tunnel ----------------------------------------------------

type tunnel struct {
	relay    *Relay
	wmu      sync.Mutex      // one writer at a time; guards conn, the streams' kept bytes and retained
	conn     *websocket.Conn // the intercom's connection, nil while the tunnel waits for it
	retained int64           // sent bytes kept for resending, all streams
	// Under wmu: streams that ended while the tunnel waited for the intercom,
	// with their unacknowledged bytes; the resume sends both (relayresume.go).
	closing           map[uint32]closedStream
	session           string // the secret to resume the tunnel with
	id, name, version string
	tls               bool
	user, addr        string
	since             time.Time
	finished          chan struct{} // closed once the port is given back
	kick              chan struct{} // another intercom came or went: its list changed
	home              atomic.Bool   // the intercom announced itself on the home network
	pong              chan struct{} // the intercom answered the gateway's ping
	ending            atomic.Bool   // the gateway ends the tunnel on purpose: no waiting
	stop              chan struct{} // closed by end
	stopOnce          sync.Once
	wake              chan struct{} // a new connection was offered
	waiting           atomic.Bool   // the tunnel broke and waits for the intercom

	mu      sync.Mutex
	ln      net.Listener // port P, nil when none was free; set after the tunnel is listed
	port    int
	streams map[uint32]*stream
	lastID  uint32 // the last even id the gateway gave out
	why     string // why the tunnel ended, for the log
	next    *resumeReq
	done    bool // run is over, nothing more is taken over
}

// end closes the tunnel from the gateway's side and notes why; it does not
// wait for the intercom to come back.
func (t *tunnel) end(why string) {
	t.ending.Store(true)
	t.setReason(why)
	t.stopOnce.Do(func() { close(t.stop) })
	if c := t.current(); c != nil {
		// A close the intercom sees, so it does not take the end for a break
		// and try to resume; it connects anew.
		msg := websocket.FormatCloseMessage(websocket.CloseNormalClosure, truncate(t.reason(), 120))
		_ = c.WriteControl(websocket.CloseMessage, msg, time.Now().Add(time.Second))
		c.Close()
	}
}

// current is the intercom's connection, nil while the tunnel waits for it.
func (t *tunnel) current() *websocket.Conn {
	t.wmu.Lock()
	defer t.wmu.Unlock()
	return t.conn
}

// setReason notes why the tunnel ended; the first reason stands.
func (t *tunnel) setReason(why string) {
	t.mu.Lock()
	if t.why == "" {
		t.why = why
	}
	t.mu.Unlock()
}

// portNow is the intercom's port P, 0 before it has one or when none was free.
// Other goroutines read it here: the tunnel is listed before its port is set.
func (t *tunnel) portNow() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.port
}

func (t *tunnel) reason() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.why == "" {
		return "unknown"
	}
	return t.why
}

// readError says in words why reading the tunnel failed: who closed it, or
// how it broke.
func readError(err error) string {
	var ce *websocket.CloseError
	if errors.As(err, &ce) {
		switch ce.Code {
		case websocket.CloseNormalClosure:
			if ce.Text != "" {
				return "the intercom closed the tunnel (" + ce.Text + ")"
			}
			return "the intercom closed the tunnel"
		case websocket.CloseGoingAway:
			return "the intercom or a proxy went away (1001 " + ce.Text + ")"
		case websocket.CloseAbnormalClosure:
			return "the connection broke without a close frame (1006)"
		}
		return fmt.Sprintf("closed with code %d %s", ce.Code, ce.Text)
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "the intercom was silent too long"
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "the connection broke (EOF)"
	}
	return err.Error()
}

// stream is one TCP connection carried in the tunnel. in holds the intercom's
// bytes for the kiosk; nil in it means the intercom closed the stream.
type stream struct {
	in      chan []byte
	pending atomic.Int64 // bytes in in, at most relayQueue
	done    chan struct{}
	once    sync.Once

	opened     chan struct{} // the intercom reached its server; gateway's streams only
	openedOnce sync.Once

	mu     sync.Mutex
	conn   net.Conn
	closed bool

	got     atomic.Uint64 // bytes of the intercom's data that arrived
	ackSent atomic.Uint64 // what the last ack to the intercom said
	// Under the tunnel's wmu: the data sent to the intercom and not yet
	// acknowledged, starting at byte keepFrom of the stream.
	keep     [][]byte
	keepFrom uint64
}

// helloMsg is the intercom's first message.
type helloMsg struct {
	Type    string            `json:"type"`
	ID      string            `json:"id"`
	Name    string            `json:"name"`
	Version string            `json:"version"`
	TLS     bool              `json:"tls"`
	Token   string            `json:"token"`
	Resume  string            `json:"resume"` // the session to resume, empty for a new tunnel
	Got     map[string]uint64 `json:"got"`    // per stream id, the bytes that arrived
}

// got is the hello's got by stream id; ids that are no number are left out.
func (h *helloMsg) got() map[uint32]uint64 {
	out := make(map[uint32]uint64, len(h.Got))
	for k, v := range h.Got {
		if id, err := strconv.ParseUint(k, 10, 32); err == nil {
			out[uint32(id)] = v
		}
	}
	return out
}

func (t *tunnel) hello() (*helloMsg, error) {
	_ = t.conn.SetReadDeadline(time.Now().Add(relayHelloWait))
	kind, msg, err := t.conn.ReadMessage()
	if err != nil {
		return nil, err
	}
	_ = t.conn.SetReadDeadline(time.Time{})
	var h helloMsg
	if kind != websocket.TextMessage || json.Unmarshal(msg, &h) != nil || h.Type != "hello" {
		return nil, errors.New("expected a hello")
	}
	if !intercomID.MatchString(h.ID) {
		return nil, errors.New("invalid intercom id")
	}
	from, ok := t.relay.ver.VerifyFrom(t.relay.store.Get().IntercomKey, h.Token, relayCallID)
	if !ok {
		return nil, errors.New("wrong intercom key")
	}
	// The token names the intercom; another intercom's id would push its tunnel out.
	if from != h.ID {
		return nil, errors.New("the token is for another intercom")
	}
	t.id, t.name, t.version, t.tls = h.ID, h.Name, h.Version, h.TLS
	return &h, nil
}

func (t *tunnel) run() {
	kiosks := t.relay.kiosksFor(t.id)
	if err := t.sendJSON(map[string]any{"type": "welcome", "gateway": t.relay.store.Get().GatewayID,
		"version": Version, "port": t.port, "kiosks": kiosks, "session": t.session}); err != nil {
		t.setReason("could not send the welcome: " + err.Error())
		return
	}
	done := make(chan struct{})
	defer t.closeAll()
	defer close(done)
	go t.watchKiosks(done, kiosks)
	go t.ackLoop(done)
	if t.ln != nil {
		go t.accept()
		go func() { // announced twice, a second apart, as mDNS asks for a new name
			t.relay.announce(t, relayRecordTTL)
			select {
			case <-time.After(time.Second):
				t.relay.announce(t, relayRecordTTL)
			case <-done:
			}
		}()
	}
	conn := t.current()
	for conn != nil {
		err := t.serve(conn)
		conn = t.lost(conn, err)
	}
}

// serve reads one connection of the intercom until it fails.
func (t *tunnel) serve(conn *websocket.Conn) error {
	conn.SetReadLimit(relayMaxMessage)
	// An intercom that vanished from the mobile network without a close would keep
	// its port and its announcement for good: whatever it sends, its keepalive
	// and WebSocket pings too, keeps the tunnel, silence beyond relayIdle ends it.
	// HA's ingress proxies pass pings on (autoping off, PING forwarded).
	idle := t.relay.idleTime()
	alive := func() { _ = conn.SetReadDeadline(time.Now().Add(idle)) }
	alive()
	conn.SetPingHandler(func(data string) error {
		alive()
		err := conn.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(relayWriteWait))
		if err != nil && !errors.Is(err, websocket.ErrCloseSent) {
			var ne net.Error
			if !errors.As(err, &ne) || !ne.Timeout() {
				return err
			}
		}
		return nil
	})
	conn.SetPongHandler(func(string) error {
		alive()
		select {
		case t.pong <- struct{}{}:
		default:
		}
		return nil
	})
	for {
		kind, msg, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		alive()
		if kind != websocket.BinaryMessage {
			// The intercom's keepalive: it asks every few minutes, and a missing pong tells it
			// that the tunnel is gone. Other control messages are ignored.
			var m struct{ Type string }
			if json.Unmarshal(msg, &m) == nil && m.Type == "ping" {
				_ = t.sendJSON(map[string]string{"type": "pong"})
			}
			continue
		}
		if len(msg) < 5 {
			t.ending.Store(true)
			return errors.New("the intercom sent a short frame")
		}
		id, payload := binary.BigEndian.Uint32(msg[1:5]), msg[5:]
		switch msg[0] {
		case frameOpen:
			t.open(id, string(payload))
		case frameData:
			t.data(id, payload)
		case frameClose:
			t.data(id, nil)
		case frameOpened:
			t.opened(id)
		case frameAck:
			if len(payload) == 8 {
				t.acked(id, binary.BigEndian.Uint64(payload))
			}
		}
	}
}

// watchKiosks tells the intercom when the kiosk list changes.
func (t *tunnel) watchKiosks(done chan struct{}, last []RelayKiosk) {
	sent, _ := json.Marshal(last)
	tick := time.NewTicker(relayKioskEvery)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return
		case <-tick.C:
		case <-t.kick:
		}
		kiosks := t.relay.kiosksFor(t.id)
		now, _ := json.Marshal(kiosks)
		if string(now) == string(sent) {
			continue
		}
		// While the tunnel waits for the intercom, the list goes with the next look.
		if t.sendJSON(map[string]any{"type": "kiosks", "kiosks": kiosks}) != nil {
			continue
		}
		sent = now
	}
}

func (t *tunnel) open(id uint32, addr string) {
	if id%2 == 0 {
		_ = t.send(frameClose, id, []byte("the intercom's stream ids are odd"))
		return
	}
	t.mu.Lock()
	_, dup := t.streams[id]
	n := len(t.streams)
	t.mu.Unlock()
	switch {
	case dup:
		_ = t.send(frameClose, id, []byte("stream id in use"))
		return
	case n >= relayMaxStreams:
		_ = t.send(frameClose, id, []byte("too many streams"))
		return
	}
	askAt, ok := t.relay.allowed(addr, t.id)
	if !ok {
		log.Printf("relay: intercom %q may not connect to %s: not a kiosk", t.name, addr)
		_ = t.send(frameClose, id, []byte("not a kiosk"))
		return
	}
	s := &stream{in: make(chan []byte, relayQueueLen), done: make(chan struct{})}
	t.mu.Lock()
	t.streams[id] = s
	t.mu.Unlock()
	go t.dial(id, s, addr, askAt)
}

// data hands the intercom's bytes to a stream, nil for its close, and never
// waits: the tunnel goes on reading for the other streams. A stream whose
// kiosk lets more than relayQueue pile up is closed.
func (t *tunnel) data(id uint32, b []byte) {
	t.mu.Lock()
	s := t.streams[id]
	t.mu.Unlock()
	if s == nil {
		return
	}
	if b != nil {
		if n := s.got.Add(uint64(len(b))); n-s.ackSent.Load() >= relayAckEvery {
			t.ack(id, s)
		}
	}
	if b == nil {
		// The intercom's close, after what is still queued: it is no sign of a
		// kiosk that does not keep up, and waits its turn without holding up
		// the tunnel.
		select {
		case s.in <- nil:
		case <-s.done:
		default:
			go func() {
				select {
				case s.in <- nil:
				case <-s.done:
				}
			}()
		}
		return
	}
	if s.pending.Add(int64(len(b))) <= relayQueue {
		select {
		case s.in <- b:
			return
		case <-s.done:
			return
		default:
		}
	}
	t.stalled(id, s)
}

// stalled closes a stream whose kiosk does not keep up.
func (t *tunnel) stalled(id uint32, s *stream) {
	select {
	case <-s.done:
		return
	default:
	}
	log.Printf("relay: intercom %q: stream %d to a kiosk stalled, closing it", t.name, id)
	t.drop(id, s, "the kiosk does not keep up")
}

// accept takes the kiosks' connections on port P and asks the intercom to
// connect each to its own server.
func (t *tunnel) accept() {
	for {
		c, err := t.ln.Accept()
		if err != nil {
			return
		}
		if t.waiting.Load() { // the intercom is not there to take it
			c.Close()
			continue
		}
		t.mu.Lock()
		if len(t.streams) >= relayMaxStreams {
			t.mu.Unlock()
			c.Close()
			continue
		}
		t.lastID += 2
		id := t.lastID
		s := &stream{in: make(chan []byte, relayQueueLen), done: make(chan struct{}), opened: make(chan struct{}), conn: c}
		t.streams[id] = s
		t.mu.Unlock()
		// Who connects goes along, so the intercom can answer each kiosk for
		// itself, e.g. with quiet hours that let some through.
		from := ""
		if a, ok := c.RemoteAddr().(*net.TCPAddr); ok {
			from = a.IP.String()
		}
		if t.send(frameOpen, id, []byte(from)) != nil {
			t.drop(id, s, "")
			continue
		}
		go t.pipe(id, s, c)
	}
}

// opened is the intercom's answer to an open from the gateway.
func (t *tunnel) opened(id uint32) {
	t.mu.Lock()
	s := t.streams[id]
	t.mu.Unlock()
	if s != nil && s.opened != nil {
		s.openedOnce.Do(func() { close(s.opened) })
	}
}

// dial connects a stream of the intercom to its kiosk. A port other than the
// kiosk's admin port must be the call port the kiosk names (askAt); the
// address it resolves to must not be the gateway's host itself.
func (t *tunnel) dial(id uint32, s *stream, addr string, askAt int) {
	if askAt != 0 && !t.relay.isCallPort(addr, askAt) {
		log.Printf("relay: intercom %q may not connect to %s: not the kiosk's call port", t.name, addr)
		t.drop(id, s, "not a kiosk")
		return
	}
	d := net.Dialer{Timeout: t.relay.dialTime(), Control: t.relay.notLocal}
	c, err := d.Dial("tcp", addr)
	if err != nil {
		if errors.Is(err, errLocalTarget) {
			log.Printf("relay: intercom %q may not connect to %s: an address of the gateway's host", t.name, addr)
			t.drop(id, s, "not a kiosk")
			return
		}
		t.drop(id, s, "unreachable")
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		c.Close()
		return
	}
	s.conn = c
	s.mu.Unlock()
	t.relay.via.Store(c.LocalAddr().String(), t)
	if t.send(frameOpened, id, nil) != nil {
		t.drop(id, s, "")
		return
	}
	t.pipe(id, s, c)
}

// pipe carries a stream both ways until either side closes it. On the
// gateway's streams it first waits for the intercom to reach its server, so
// the kiosk's first bytes are not sent before the intercom can take them.
func (t *tunnel) pipe(id uint32, s *stream, c net.Conn) {
	// A fixed send buffer: otherwise the kernel grows it to megabytes, and a
	// kiosk that stopped reading takes that much before a write waits, long
	// past relayStall.
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetWriteBuffer(relayKioskBuffer)
	}
	go func() { // intercom → kiosk
		for {
			select {
			case b := <-s.in:
				if b == nil {
					t.drop(id, s, "")
					return
				}
				s.pending.Add(-int64(len(b)))
				if err := writeKiosk(c, b); err != nil {
					var ne net.Error
					if errors.As(err, &ne) && ne.Timeout() {
						t.stalled(id, s)
					} else {
						t.drop(id, s, "")
					}
					return
				}
			case <-s.done:
				return
			}
		}
	}()
	if s.opened != nil {
		select {
		case <-s.opened:
		case <-s.done:
			return
		case <-time.After(relayOpenWait):
			t.drop(id, s, "")
			return
		}
	}
	buf := make([]byte, relayChunk) // kiosk → intercom
	for {
		n, err := c.Read(buf)
		if n > 0 {
			if e := t.sendData(id, s, buf[:n]); e != nil {
				if errors.Is(e, errRetain) {
					log.Printf("relay: intercom %q: stream %d has more unacknowledged data than it may keep, closing it", t.name, id)
					t.drop(id, s, "too much unacknowledged data")
					return
				}
				break
			}
		}
		if err != nil {
			break
		}
	}
	t.drop(id, s, "")
}

// writeKiosk writes in pieces, each with relayStall to go out: a kiosk that
// takes nothing for that long fails the write, a slow one does not.
func writeKiosk(c net.Conn, b []byte) error {
	for len(b) > 0 {
		n := min(len(b), relayChunk)
		_ = c.SetWriteDeadline(time.Now().Add(relayStall))
		if _, err := c.Write(b[:n]); err != nil {
			return err
		}
		b = b[n:]
	}
	return nil
}

// drop ends a stream once: it closes the kiosk side and tells the intercom.
func (t *tunnel) drop(id uint32, s *stream, reason string) {
	s.once.Do(func() {
		close(s.done)
		s.mu.Lock()
		s.closed = true
		c := s.conn
		s.mu.Unlock()
		if c != nil {
			c.Close()
			t.relay.via.CompareAndDelete(c.LocalAddr().String(), t)
		}
		t.mu.Lock()
		if t.streams[id] == s {
			delete(t.streams, id)
		}
		t.mu.Unlock()
		t.wmu.Lock()
		defer t.wmu.Unlock()
		err := t.write(websocket.BinaryMessage, closeFrame(id, reason))
		if err != nil && !t.ending.Load() {
			// The tunnel waits for the intercom, or just broke: the stream's
			// unacknowledged bytes and its close go out when it comes back.
			if t.closing == nil {
				t.closing = map[uint32]closedStream{}
			}
			t.closing[id] = closedStream{s, reason}
			return
		}
		t.retained -= s.trim(^uint64(0))
	})
}

func (t *tunnel) closeAll() {
	t.mu.Lock()
	all := make(map[uint32]*stream, len(t.streams))
	for id, s := range t.streams {
		all[id] = s
	}
	t.mu.Unlock()
	for id, s := range all {
		t.drop(id, s, "")
	}
}

func (t *tunnel) send(kind byte, id uint32, payload []byte) error {
	b := make([]byte, 5+len(payload))
	b[0] = kind
	binary.BigEndian.PutUint32(b[1:5], id)
	copy(b[5:], payload)
	t.wmu.Lock()
	defer t.wmu.Unlock()
	return t.write(websocket.BinaryMessage, b)
}

func (t *tunnel) sendJSON(v any) error {
	b, _ := json.Marshal(v)
	t.wmu.Lock()
	defer t.wmu.Unlock()
	return t.write(websocket.TextMessage, b)
}

// write sends one message on the intercom's connection; the caller holds wmu.
// A connection that fails is closed, so the read side notices at once and
// waits for the intercom.
func (t *tunnel) write(kind int, b []byte) error {
	if t.conn == nil {
		return errLost
	}
	_ = t.conn.SetWriteDeadline(time.Now().Add(relayWriteWait))
	err := t.conn.WriteMessage(kind, b)
	if err != nil {
		t.conn.Close()
	}
	return err
}

// truncate cuts s to at most n bytes, at the start of a character.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// tunnelFrom is the tunnel whose stream connects from remote, as one of the
// gateway's own servers sees it, nil when none does.
func (r *Relay) tunnelFrom(remote string) *tunnel {
	if v, ok := r.via.Load(remote); ok {
		return v.(*tunnel)
	}
	return nil
}
