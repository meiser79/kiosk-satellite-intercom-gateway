package gateway

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// Lines: kiosks the gateway offers for calling out. An intercom or a kiosk
// calls a line like any kiosk, and the gateway puts the call through to the
// line's number on the PBX, from a bridge's SIP account.
//
// For each line the gateway is the callee of Kiosk Satellite's intercom wire
// (docs/intercom.md) on the line's own ports, one plain and one with TLS: it
// answers the identity probe, takes the call and says "ringing", calls the
// PBX, sends "answer" once the PBX answers, and takes the caller's audio
// socket. The wire's call request does not name whom it calls, so the port
// tells the lines apart. A line is announced over mDNS like a kiosk, at the
// gateway's address and its plain port, and listed to the intercoms in the
// relay's tunnel.

const (
	lineMaxCalls  = 4                // at once, over all lines
	lineAudioWait = 12 * time.Second // for the caller's audio socket after the answer
)

var callIDRE = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

// LineID is a line's kiosk id: the gateway's own and the line's, so it stays
// the same.
func LineID(gatewayID, lineID string) string { return "line-" + gatewayID + "-" + lineID }

type lineCaller struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Address string `json:"address"`
	Port    int    `json:"port"`
	TLS     bool   `json:"tls"`
	// Reconnects: the intercom opens its sockets again after it lost them,
	// and the call is held for it (resume.go).
	Reconnects bool `json:"reconnects"`
}

// lineCall is one call to a line.
type lineCall struct {
	id     string
	line   Line
	caller lineCaller
	host   string // where the caller's signals go: where its request came from; under Manager.mu, as caller.Port
	since  time.Time
	cancel context.CancelFunc
	audio  chan *websocket.Conn

	state string // calling, in_call; under Manager.mu
}

// line is the enabled line with this id in cfg.
func (c Config) line(id string) (Line, bool) {
	for _, l := range c.Lines {
		if l.ID == id && l.Enabled {
			return l, true
		}
	}
	return Line{}, false
}

// ---- the kiosk's side of the wire ---------------------------------------------------

// LineHandler serves the line with this id: its identity, calls to it, their
// signals and their audio. It is what each of the line's ports serves.
func (m *Manager) LineHandler(lineID string) http.Handler {
	const prefix = "/api/intercom/call/"
	const audioPrefix = "/api/intercom/audio/"
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/api/intercom/identity":
			m.lineIdentity(w, req, lineID)
		case req.Method == http.MethodPost && req.URL.Path == "/api/intercom/call":
			m.lineInvite(w, req, lineID)
		case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, audioPrefix):
			m.lineAudio(w, req, strings.TrimPrefix(req.URL.Path, audioPrefix))
		case req.Method == http.MethodPost && strings.HasPrefix(req.URL.Path, prefix):
			var body struct {
				Action string     `json:"action"`
				From   resumeFrom `json:"from"`
			}
			if err := json.NewDecoder(io.LimitReader(req.Body, 1<<16)).Decode(&body); err != nil {
				http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
				return
			}
			if !m.lineSignal(w, req, strings.TrimPrefix(req.URL.Path, prefix), body.Action, body.From) {
				if body.Action == "resume" {
					resumeGone(w)
				} else {
					http.Error(w, `{"error":"no such call"}`, http.StatusNotFound)
				}
			}
		default:
			http.NotFound(w, req)
		}
	})
}

// lineIdentity answers the identity probe. The endpoint is the line's port
// whose encryption the asker uses: an intercom shows a kiosk with another
// setting as a TLS mismatch and does not call it.
func (m *Manager) lineIdentity(w http.ResponseWriter, req *http.Request, lineID string) {
	cfg := m.store.Get()
	l, on := cfg.line(lineID)
	if !on {
		http.NotFound(w, req) // as a kiosk without intercom
		return
	}
	tls := m.callerTLS(req)
	port := l.Port
	if tls {
		port++
	}
	writeLineJSON(w, http.StatusOK, map[string]any{
		"id": LineID(cfg.GatewayID, l.ID), "name": l.Name, "version": "intercom-gateway/" + Version,
		"enabled": true, "key": KeyFingerprint(cfg.IntercomKey), "dnd": false, "video": false, "resume": true,
		"endpoint": map[string]any{"port": port, "tls": tls},
	})
}

// callerTLS guesses whether the intercom asking uses TLS: from its own
// announcement on the network, or, through the relay, from its tunnel. A
// request over TLS settles it.
func (m *Manager) callerTLS(req *http.Request) bool {
	if req.TLS != nil {
		return true
	}
	if t := m.relay.tunnelFrom(req.RemoteAddr); t != nil {
		return t.tls // through this intercom's tunnel
	}
	host, _, _ := net.SplitHostPort(req.RemoteAddr)
	if ip := m.relay.lanIP(); host == "127.0.0.1" || host == "::1" || ip != nil && ip.String() == host {
		// Through the relay, which connects from the gateway itself.
		for _, t := range m.relay.tunnels() {
			if t.tls {
				return true
			}
		}
		return false
	}
	if d := m.Discovery(); d != nil {
		for _, k := range d.List() {
			if k.Address == host {
				return k.TLS
			}
		}
	}
	return false
}

func writeLineJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// lineInvite takes a call to a line: POST /api/intercom/call.
func (m *Manager) lineInvite(w http.ResponseWriter, req *http.Request, lineID string) {
	var body struct {
		Call string     `json:"call"`
		Kind string     `json:"kind"`
		From lineCaller `json:"from"`
	}
	if err := json.NewDecoder(io.LimitReader(req.Body, 1<<16)).Decode(&body); err != nil || !callIDRE.MatchString(body.Call) {
		writeLineJSON(w, http.StatusBadRequest, map[string]string{"status": "invalid"})
		return
	}
	m.mu.Lock()
	cfg := m.cfg
	ua := m.ua
	m.mu.Unlock()
	tok := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
	from, ok := m.ver.VerifyFrom(cfg.IntercomKey, tok, body.Call)
	if !ok || from == "" || from != body.From.ID {
		writeLineJSON(w, http.StatusForbidden, map[string]string{"status": "key"})
		return
	}
	l, on := cfg.line(lineID)
	if !on || ua == nil {
		writeLineJSON(w, http.StatusOK, map[string]string{"status": "off"})
		return
	}
	if body.Kind != "" && body.Kind != "call" {
		// An announcement has no one to hear it.
		writeLineJSON(w, http.StatusOK, map[string]string{"status": "dnd"})
		return
	}
	host, _, _ := net.SplitHostPort(req.RemoteAddr)
	if body.From.Port < 1 || body.From.Port > 65535 || host == "" {
		writeLineJSON(w, http.StatusBadRequest, map[string]string{"status": "invalid"})
		return
	}
	var acct string
	for _, b := range cfg.Bridges {
		if b.ID == l.Bridge && b.Enabled {
			acct = b.User
		}
	}
	if acct == "" {
		writeLineJSON(w, http.StatusOK, map[string]string{"status": "off"})
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &lineCall{id: body.Call, line: l, caller: body.From, host: host, since: time.Now(), cancel: cancel,
		audio: make(chan *websocket.Conn, 1), state: "calling"}
	m.mu.Lock()
	if m.lineCalls[c.id] != nil || len(m.lineCalls) >= lineMaxCalls {
		m.mu.Unlock()
		cancel()
		writeLineJSON(w, http.StatusOK, map[string]string{"status": "busy"})
		return
	}
	m.lineCalls[c.id] = c
	m.mu.Unlock()
	log.Printf("line %q: %q calls, dialing %s from %s", l.Name, c.caller.Name, l.Number, acct)
	writeLineJSON(w, http.StatusOK, map[string]any{"status": "ringing", "video": false})
	go m.runLine(ctx, c, ua, cfg, acct)
}

// runLine places the SIP call and carries the audio until one side ends.
func (m *Manager) runLine(ctx context.Context, c *lineCall, ua *SIPUA, cfg Config, acct string) {
	ic := newICClient(cfg.IntercomKey, LineID(cfg.GatewayID, c.line.ID), c.line.Name)
	defer func() {
		c.cancel()
		m.mu.Lock()
		delete(m.lineCalls, c.id)
		// An audio socket that came too late: lineAudio hands it over only
		// while the call is listed, so none comes after this.
		select {
		case conn := <-c.audio:
			conn.Close()
		default:
		}
		m.mu.Unlock()
		log.Printf("line %q: %q done after %s", c.line.Name, c.caller.Name, time.Since(c.since).Round(time.Second))
	}()
	signal := func(action string) {
		sctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		sch := "http"
		if c.caller.TLS {
			sch = "https"
		}
		m.mu.Lock()
		host, port := c.host, c.caller.Port // a resume may move them
		m.mu.Unlock()
		u := sch + "://" + net.JoinHostPort(host, strconv.Itoa(port)) + "/api/intercom/call/" + c.id
		if code, _, err := ic.post(sctx, u, c.id, map[string]string{"action": action}); err != nil || code != http.StatusOK {
			log.Printf("line %q: %q: %s not delivered (HTTP %d, %v)", c.line.Name, c.caller.Name, action, code, err)
		}
	}

	sip, err := ua.Dial(ctx, acct, c.line.Number, c.caller.Name, cfg.SIP.RTPMin, cfg.SIP.RTPMax)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return // the caller hung up
		}
		log.Printf("line %q: the PBX did not put %q through: %v", c.line.Name, c.caller.Name, err)
		signal("decline")
		return
	}
	rtp := sip.RTP()
	signal("answer")
	var conn *websocket.Conn
	select {
	case conn = <-c.audio:
	case <-ctx.Done():
		sip.Hangup()
		return
	case <-sip.Done():
		signal("hangup")
		return
	case <-time.After(lineAudioWait):
		log.Printf("line %q: %q answered but opened no audio", c.line.Name, c.caller.Name)
		sip.Hangup()
		signal("hangup")
		return
	}
	m.mu.Lock()
	c.state = "in_call"
	reconnects := c.caller.Reconnects
	m.mu.Unlock()
	voice := &callVoice{onAudio: rtp.PushFromKiosk}
	if reconnects {
		voice.ping = resumePing
	}
	l := voice.use(conn)
	rtp.Start(voice.send)
	var hold *time.Timer
	var held <-chan time.Time
	for {
		select {
		case <-sip.Done():
			log.Printf("line %q: the PBX ended %q's call (%s)", c.line.Name, c.caller.Name, sip.Reason())
			voice.close()
			signal("hangup")
			return
		case <-ctx.Done():
			voice.close()
			sip.Hangup()
			return
		case conn := <-c.audio:
			// The caller reconnected, also before its old socket was seen to go.
			if hold != nil {
				hold.Stop()
				hold, held = nil, nil
				log.Printf("line %q: %q is back", c.line.Name, c.caller.Name)
			} else {
				log.Printf("line %q: %q reconnected its audio", c.line.Name, c.caller.Name)
			}
			l = voice.use(conn)
		case <-held:
			log.Printf("line %q: %q did not come back", c.line.Name, c.caller.Name)
			sip.Hangup()
			signal("hangup")
			return
		case <-l.ended:
			m.mu.Lock()
			reconnects = c.caller.Reconnects
			m.mu.Unlock()
			if !reconnects || !l.lost() {
				sip.Hangup()
				return
			}
			if hold == nil {
				log.Printf("line %q: %q's audio was lost, holding the call", c.line.Name, c.caller.Name)
				hold = time.NewTimer(ResumeGrace)
				held = hold.C
			}
			l = &link{ended: make(chan struct{})} // waits for the next socket
		}
	}
}

// lineSignal takes the caller's signals for a call to a line; false when the
// call is not one.
func (m *Manager) lineSignal(w http.ResponseWriter, req *http.Request, id string, action string, moved resumeFrom) bool {
	m.mu.Lock()
	c, key := m.lineCalls[id], m.cfg.IntercomKey
	m.mu.Unlock()
	if c == nil {
		return false
	}
	tok := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
	if from, ok := m.ver.VerifyFrom(key, tok, id); !ok || from != c.caller.ID {
		http.Error(w, `{"error":"refused"}`, http.StatusForbidden)
		return true
	}
	switch action {
	case "hangup", "cancel", "decline", "missed":
		c.cancel()
	case "resume":
		// The caller changed network: its signals go where this came from,
		// to the port it names, and it opens its audio socket again.
		host, ok := resumeHost(req, moved)
		if !ok {
			writeLineJSON(w, http.StatusBadRequest, map[string]string{"status": "invalid"})
			return true
		}
		m.mu.Lock()
		if moved.TLS != c.caller.TLS {
			m.mu.Unlock()
			writeLineJSON(w, http.StatusConflict, map[string]string{"status": "tls"})
			return true
		}
		c.host, c.caller.Port, c.caller.Reconnects = host, moved.Port, true
		state := c.state
		m.mu.Unlock()
		if state == "calling" {
			state = "ringing" // as the callee: the PBX still rings
		}
		log.Printf("line %q: %q moved to %s", c.line.Name, c.caller.Name, net.JoinHostPort(host, strconv.Itoa(moved.Port)))
		writeLineJSON(w, http.StatusOK, map[string]string{"status": "resumed", "state": state})
		return true
	}
	writeLineJSON(w, http.StatusOK, map[string]bool{"ok": true})
	return true
}

var lineUpgrader = websocket.Upgrader{
	ReadBufferSize: 8192, WriteBufferSize: 8192,
	CheckOrigin: func(*http.Request) bool { return true }, // the token is the check
}

// lineAudio takes the caller's audio socket: GET /api/intercom/audio/<id>.
func (m *Manager) lineAudio(w http.ResponseWriter, req *http.Request, id string) {
	m.mu.Lock()
	c, key := m.lineCalls[id], m.cfg.IntercomKey
	m.mu.Unlock()
	if c == nil {
		http.Error(w, `{"error":"refused"}`, http.StatusForbidden)
		return
	}
	if from, ok := m.ver.VerifyFrom(key, req.URL.Query().Get("token"), id); !ok || from != c.caller.ID {
		http.Error(w, `{"error":"refused"}`, http.StatusForbidden)
		return
	}
	conn, err := lineUpgrader.Upgrade(w, req, nil)
	if err != nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.lineCalls[id] != c {
		conn.Close() // the call ended meanwhile
		return
	}
	select {
	case c.audio <- conn:
	default:
		conn.Close() // one is waiting already
	}
}

// lineCallsLocked lists the calls to the lines for the status page; m.mu is held.
func (m *Manager) lineCallsLocked() []CallStatus {
	out := []CallStatus{}
	for _, c := range m.lineCalls {
		out = append(out, CallStatus{Bridge: c.line.Name, From: c.caller.Name, State: c.state,
			Seconds: int(time.Since(c.since).Seconds())})
	}
	return out
}

// ---- the lines' ports ------------------------------------------------------------

// lineServers keeps a listener on each enabled line's ports.
type lineServers struct {
	mu   sync.Mutex
	on   bool
	cert *tls.Certificate
	srv  map[int]lineServer // by port
}

type lineServer struct {
	line string
	tls  bool
	srv  *http.Server
}

// ServeLines makes the gateway listen on the lines' ports from the next
// Reload on, with TLS on the second port of each when cert is not nil.
func (m *Manager) ServeLines(cert *tls.Certificate) {
	m.lines.mu.Lock()
	m.lines.on, m.lines.cert = true, cert
	m.lines.mu.Unlock()
}

// syncLines opens the ports of the enabled lines and closes the rest.
func (m *Manager) syncLines(cfg Config) {
	s := &m.lines
	s.mu.Lock()
	defer s.mu.Unlock()
	want := map[int]lineServer{}
	if s.on {
		for _, l := range cfg.Lines {
			if !l.Enabled {
				continue
			}
			want[l.Port] = lineServer{line: l.ID}
			if s.cert != nil {
				want[l.Port+1] = lineServer{line: l.ID, tls: true}
			}
		}
	}
	for port, ls := range s.srv {
		if w, ok := want[port]; !ok || w.line != ls.line || w.tls != ls.tls {
			ls.srv.Close()
			delete(s.srv, port)
		}
	}
	if s.srv == nil {
		s.srv = map[int]lineServer{}
	}
	for port, w := range want {
		if _, ok := s.srv[port]; ok {
			continue
		}
		ln, err := net.Listen("tcp", ":"+strconv.Itoa(port))
		if err != nil {
			log.Printf("line: port %d: %v", port, err)
			continue
		}
		srv := &http.Server{Handler: m.LineHandler(w.line), ReadHeaderTimeout: 10 * time.Second}
		if w.tls {
			srv.TLSConfig = &tls.Config{Certificates: []tls.Certificate{*s.cert}}
			go srv.ServeTLS(ln, "", "")
		} else {
			go srv.Serve(ln)
		}
		w.srv = srv
		s.srv[port] = w
	}
}

// ---- announcing them -------------------------------------------------------------

// lineKiosks are the enabled lines as the kiosks and intercoms see them.
func (r *Relay) lineKiosks() []DiscoveredKiosk {
	ip := r.lanIP()
	if ip == nil {
		return nil
	}
	cfg := r.store.Get()
	var out []DiscoveredKiosk
	for _, l := range cfg.Lines {
		if l.Enabled {
			out = append(out, DiscoveredKiosk{ID: LineID(cfg.GatewayID, l.ID), Name: l.Name, Version: Version,
				Address: ip.String(), Port: l.Port, Seen: time.Now(), Relay: true})
		}
	}
	return out
}

// announceLines sends the enabled lines' records, and a goodbye once for each
// line that went away or moved.
func (r *Relay) announceLines() {
	r.say.Lock()
	defer r.say.Unlock()
	if r.silent {
		return
	}
	d := r.disc()
	if d == nil {
		return
	}
	now := map[string]DiscoveredKiosk{}
	for _, k := range r.lineKiosks() {
		now[k.ID] = k
	}
	// Goodbyes first, so that the records of a line that moved come after its
	// goodbye and stand.
	for id, k := range r.linesSaid {
		if n, ok := now[id]; ok && n.Port == k.Port && n.Name == k.Name && n.Address == k.Address {
			continue
		}
		if ip := net.ParseIP(k.Address); ip != nil {
			d.Send(IntercomAnnouncement(k.ID, k.Name, k.Version, k.Port, false, ip, 0))
		}
	}
	for _, k := range now {
		d.Send(IntercomAnnouncement(k.ID, k.Name, k.Version, k.Port, false, net.ParseIP(k.Address), relayRecordTTL))
	}
	r.linesSaid = now
}

// isLine is whether id is an enabled line's.
func (r *Relay) isLine(id string) bool {
	for _, k := range r.lineKiosks() {
		if k.ID == id {
			return true
		}
	}
	return false
}

// linePort is whether p is one of an enabled line's ports.
func (r *Relay) linePort(p int) bool {
	for _, l := range r.store.Get().Lines {
		if l.Enabled && (p == l.Port || p == l.Port+1) {
			return true
		}
	}
	return false
}
