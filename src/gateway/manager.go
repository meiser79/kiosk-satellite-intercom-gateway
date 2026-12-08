package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

type regStatus struct {
	State  string
	Detail string
}

type Manager struct {
	store               *Store
	sigPort, sigTLSPort int

	mu        sync.Mutex
	cfg       Config
	ic        *icClient
	ua        *SIPUA
	uaSIP     SIPConfig // what ua was started with, to tell whether a new
	uaAccts   []acctCfg // configuration needs a new one
	ver       Verifier
	legs      map[string]*leg
	runs      map[*callRun]struct{}
	reg       map[string]regStatus
	disc      *Discovery
	lineCalls map[string]*lineCall // calls to the lines, by call id
	lines     lineServers

	relay *Relay
}

func NewManager(store *Store, sigPort, sigTLSPort int) *Manager {
	m := &Manager{
		store: store, sigPort: sigPort, sigTLSPort: sigTLSPort,
		legs: map[string]*leg{}, runs: map[*callRun]struct{}{}, reg: map[string]regStatus{},
		lineCalls: map[string]*lineCall{},
	}
	m.relay = NewRelay(store, m.Discovery)
	m.relay.selfPorts = map[int]bool{}
	for _, p := range []int{sigPort, sigTLSPort} {
		if p > 0 {
			m.relay.selfPorts[p] = true
		}
	}
	return m
}

// Relay is where intercoms away from home connect to the kiosks.
func (m *Manager) Relay() *Relay { return m.relay }

// SetDiscovery hands over the mDNS browser. Without one kiosks are called at
// their configured address.
func (m *Manager) SetDiscovery(d *Discovery) {
	m.mu.Lock()
	m.disc = d
	m.mu.Unlock()
	d.SetRelayHooks(m.relay.OnQuery, m.relay.Announces, m.relay.AtHome, m.relay.Relayed)
	go m.relay.AnnounceLoop()
}

// Discovery returns the mDNS browser, nil when there is none.
func (m *Manager) Discovery() *Discovery {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.disc
}

// kioskAddr is where to reach a kiosk now: where mDNS last heard it when it
// was added from there, its configured address otherwise.
func (m *Manager) kioskAddr(k Kiosk) (string, int) {
	if d := m.Discovery(); d != nil && k.ID != "" {
		if p, ok := d.Lookup(k.ID); ok {
			return p.Address, p.Port
		}
	}
	return k.Host, k.Port
}

// Reload applies a saved configuration. The SIP side starts anew, and the
// accounts register again, only when the PBX settings or the enabled bridges'
// accounts changed; any other change leaves it, and its calls, as they are.
func (m *Manager) Reload(cfg Config) error {
	m.syncLines(cfg)
	m.relay.Reload()
	var accts []acctCfg
	for _, b := range cfg.Bridges {
		if b.Enabled && b.User != "" {
			accts = append(accts, acctCfg{User: b.User, AuthUser: b.AuthUser, Password: b.Password})
		}
	}
	m.mu.Lock()
	keep := m.ua != nil && m.uaSIP == cfg.SIP && slices.Equal(m.uaAccts, accts)
	m.cfg = cfg
	m.ic = newICClient(cfg.IntercomKey, cfg.GatewayID, gatewayName)
	if keep {
		m.mu.Unlock()
		return nil
	}
	old := m.ua
	m.ua, m.uaSIP, m.uaAccts = nil, SIPConfig{}, nil
	m.reg = map[string]regStatus{}
	m.mu.Unlock()
	if old != nil {
		old.Close()
	}

	if len(accts) == 0 || cfg.SIP.Server == "" {
		return nil
	}
	ua, err := NewSIPUA(cfg.SIP, accts, m.onInvite, m.onReg)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.ua, m.uaSIP, m.uaAccts = ua, cfg.SIP, accts
	m.mu.Unlock()
	return nil
}

func (m *Manager) Close() {
	m.relay.Goodbye()
	m.lines.mu.Lock()
	m.lines.on = false
	m.lines.mu.Unlock()
	m.syncLines(Config{})
	m.mu.Lock()
	ua := m.ua
	m.ua = nil
	m.mu.Unlock()
	if ua != nil {
		ua.Close()
	}
}

func (m *Manager) onReg(user, state, detail string) {
	m.mu.Lock()
	m.reg[user] = regStatus{state, detail}
	m.mu.Unlock()
}

// ---- one call from the PBX --------------------------------------------------

type leg struct {
	id     string
	kiosk  Kiosk
	info   *kioskInfo // under run.mu: a resume moves it
	status string     // written under run.mu, which the status page reads it under
	run    *callRun
	// reconnects: the callee said it opens its sockets again after a change
	// of network, and the call is held for it (resume.go). Under run.mu.
	reconnects bool
}

func (l *leg) setStatus(s string) { l.run.mu.Lock(); l.status = s; l.run.mu.Unlock() }

// target is where the leg's kiosk is reached now.
func (l *leg) target() *kioskInfo { l.run.mu.Lock(); defer l.run.mu.Unlock(); return l.info }

type legEvent struct {
	leg    *leg
	action string
}

type callRun struct {
	m      *Manager
	c      *SIPCall
	br     Bridge
	cfg    Config
	ic     *icClient
	events chan legEvent
	legs   []*leg
	since  time.Time

	mu     sync.Mutex // guards state, winner and the legs' status, info and reconnects
	state  string
	winner *leg                 // the leg in the call
	audio  chan *websocket.Conn // the winner's audio socket again, after a resume
}

func (r *callRun) setState(s string) { r.mu.Lock(); r.state = s; r.mu.Unlock() }

func (m *Manager) onInvite(c *SIPCall) {
	m.mu.Lock()
	cfg, ic := m.cfg, m.ic
	m.mu.Unlock()
	var br *Bridge
	for i := range cfg.Bridges {
		if cfg.Bridges[i].Enabled && cfg.Bridges[i].User == c.Account() {
			br = &cfg.Bridges[i]
		}
	}
	if br == nil || ic == nil {
		c.Reject(404, "Not Found")
		return
	}
	if cfg.IntercomKey == "" {
		log.Printf("call: no intercom key configured")
		c.Reject(503, "Service Unavailable")
		return
	}
	r := &callRun{m: m, c: c, br: *br, cfg: cfg, ic: ic, events: make(chan legEvent, 32), since: time.Now(), state: "calling",
		audio: make(chan *websocket.Conn, 1)}
	// The legs are there before the status page can see the run.
	for _, k := range r.br.Kiosks {
		r.legs = append(r.legs, &leg{id: randHex(8), kiosk: k, run: r})
	}
	m.mu.Lock()
	m.runs[r] = struct{}{}
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.runs, r)
		for _, l := range r.legs {
			delete(m.legs, l.id)
		}
		m.mu.Unlock()
	}()
	r.exec()
}

func routeIP(host string, port int) string {
	c, err := net.Dial("udp4", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return ""
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).IP.String()
}

// inviteLegs probes and rings every kiosk of the bridge in parallel. The
// caller hears it ring as soon as the first kiosk rings, not only once the
// slowest one has answered or failed.
func (r *callRun) inviteLegs(kind string) {
	r.m.mu.Lock()
	for _, l := range r.legs {
		r.m.legs[l.id] = l
	}
	r.m.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for _, l := range r.legs {
		wg.Add(1)
		go func(l *leg) {
			defer wg.Done()
			host, admin := r.m.kioskAddr(l.kiosk)
			if host != l.kiosk.Host || admin != l.kiosk.Port {
				log.Printf("call %s: %s now at %s:%d", r.c.callID, l.kiosk.Name, host, admin)
			}
			info, err := r.ic.probe(ctx, host, admin)
			if err != nil {
				l.setStatus("unreachable")
				log.Printf("call %s: %s: %v", r.c.callID, l.kiosk.Name, err)
				return
			}
			r.mu.Lock()
			l.info = info
			r.mu.Unlock()
			if why := r.ic.check(info); why != "" {
				l.setStatus(why)
				return
			}
			port := r.m.sigPort
			if info.CallTLS {
				port = r.m.sigTLSPort
			}
			st, reconnects := r.ic.invite(ctx, info, l.id, kind, routeIP(info.Host, info.CallPort), port, r.c.CallerLabel())
			r.mu.Lock()
			l.status, l.reconnects = st, reconnects
			r.mu.Unlock()
			if kind == "call" && (l.status == "ringing" || l.status == "auto") {
				r.c.Ringing()
				r.setState("ringing")
			}
		}(l)
	}
	wg.Wait()
	for _, l := range r.legs {
		log.Printf("call %s: %s -> %s", r.c.callID, l.kiosk.Name, l.status)
	}
}

func rejectFor(legs []*leg) (int, string) {
	allBusy := len(legs) > 0
	for _, l := range legs {
		switch l.status {
		case "key", "tls", "off", "refused":
			return 503, "Service Unavailable"
		case "dnd", "busy":
		default:
			allBusy = false
		}
	}
	if allBusy {
		return 486, "Busy Here"
	}
	return 480, "Temporarily Unavailable"
}

func (r *callRun) cancelLegs(except *leg) {
	for _, l := range r.legs {
		info := l.target()
		r.mu.Lock()
		ringing := l.status == "ringing" || l.status == "auto"
		r.mu.Unlock()
		if l == except || info == nil || !ringing {
			continue
		}
		go func(l *leg) {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			_ = r.ic.signal(ctx, info, l.id, "cancel")
		}(l)
	}
}

func (r *callRun) exec() {
	announce := r.br.Mode == "announce"
	kind := "call"
	if announce {
		kind = "broadcast"
	}
	r.inviteLegs(kind)
	var active []*leg
	for _, l := range r.legs {
		if (!announce && (l.status == "ringing" || l.status == "auto")) || (announce && l.status == "listening") {
			active = append(active, l)
		}
	}
	select {
	case <-r.c.Done(): // the caller gave up while we probed
		r.cancelLegs(nil)
		return
	default:
	}
	if len(active) == 0 {
		code, reason := rejectFor(r.legs)
		r.c.Reject(code, reason)
		return
	}
	var links []*link
	var winners []*leg
	if announce {
		r.setState("announcing")
		links, winners = r.openAudio(active)
		if len(links) == 0 {
			r.c.Reject(480, "Temporarily Unavailable")
			return
		}
	} else {
		r.c.Ringing()
		r.setState("ringing")
		w := r.waitAnswer(active)
		if w == nil {
			return
		}
		links, winners = r.openAudio([]*leg{w})
		if len(links) == 0 {
			r.c.Reject(503, "Service Unavailable")
			return
		}
	}
	rtp, err := r.c.Answer(r.cfg.SIP.RTPMin, r.cfg.SIP.RTPMax)
	if err != nil {
		log.Printf("call %s: answer: %v", r.c.callID, err)
		for _, l := range links {
			l.close()
		}
		r.hangupKiosks(winners)
		return
	}
	r.session(rtp, links, winners, announce)
}

// waitAnswer returns the leg that answered first, or nil when the call is over.
func (r *callRun) waitAnswer(active []*leg) *leg {
	timeout := time.NewTimer(time.Duration(r.cfg.SIP.RingTimeout) * time.Second)
	defer timeout.Stop()
	pending := map[*leg]bool{}
	for _, l := range active {
		pending[l] = true
	}
	declined := false
	for {
		select {
		case <-r.c.Done():
			r.cancelLegs(nil)
			return nil
		case <-timeout.C:
			r.cancelLegs(nil)
			r.c.Reject(480, "Temporarily Unavailable")
			return nil
		case ev := <-r.events:
			if !pending[ev.leg] {
				continue
			}
			switch ev.action {
			case "answer":
				r.cancelLegs(ev.leg)
				return ev.leg
			case "decline", "missed":
				delete(pending, ev.leg)
				ev.leg.setStatus(ev.action)
				declined = declined || ev.action == "decline"
				if len(pending) == 0 {
					if declined {
						r.c.Reject(603, "Decline")
					} else {
						r.c.Reject(480, "Temporarily Unavailable")
					}
					return nil
				}
			}
		}
	}
}

// openAudio dials the audio socket of each leg. It returns the links that came up.
func (r *callRun) openAudio(legs []*leg) ([]*link, []*leg) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	type res struct {
		l *leg
		k *link
	}
	ch := make(chan res, len(legs))
	for _, l := range legs {
		go func(l *leg) {
			conn, err := r.ic.dialAudio(ctx, l.target(), l.id)
			if err != nil {
				log.Printf("call %s: audio %s: %v", r.c.callID, l.kiosk.Name, err)
				ch <- res{l, nil}
				return
			}
			ch <- res{l, newLink(conn)}
		}(l)
	}
	var links []*link
	var ok []*leg
	for range legs {
		x := <-ch
		if x.k != nil {
			links = append(links, x.k)
			ok = append(ok, x.l)
		} else {
			go func(l *leg) {
				c2, c := context.WithTimeout(context.Background(), 4*time.Second)
				defer c()
				_ = r.ic.signal(c2, l.target(), l.id, "hangup")
			}(x.l)
		}
	}
	return links, ok
}

func (r *callRun) hangupKiosks(legs []*leg) {
	for _, l := range legs {
		go func(l *leg) {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			_ = r.ic.signal(ctx, l.target(), l.id, "hangup")
		}(l)
	}
}

func (r *callRun) session(rtp *rtpSession, links []*link, legs []*leg, announce bool) {
	if !announce {
		r.callSession(rtp, links[0], legs[0])
		return
	}
	r.setState("in_call")
	log.Printf("call %s: in call with %d kiosk(s)", r.c.callID, len(links))
	if !announce {
		links[0].onAudio = rtp.PushFromKiosk
	}
	for _, l := range links {
		l.start()
	}
	rtp.Start(func(frame []byte) {
		for _, l := range links {
			l.send(frame)
		}
	})
	sessDone := make(chan struct{})
	allEnded := make(chan struct{})
	go func() {
		for _, l := range links {
			select {
			case <-l.ended:
			case <-sessDone:
				return
			}
		}
		close(allEnded)
	}()
	kioskHungUp := false
	for over := false; !over; {
		select {
		case <-r.c.Done():
			over = true
		case <-allEnded:
			kioskHungUp = true
			r.c.Hangup()
			over = true
		case ev := <-r.events:
			// A kiosk's hangup ends its part even when its audio socket hangs,
			// as it may through the relay over mobile data.
			if ev.action != "hangup" {
				continue
			}
			for i, l := range legs {
				if l == ev.leg {
					log.Printf("call %s: %s hung up", r.c.callID, l.kiosk.Name)
					links[i].hangup()
				}
			}
		}
	}
	close(sessDone)
	for _, l := range links {
		l.close()
	}
	if !kioskHungUp {
		r.hangupKiosks(legs)
	}
	log.Printf("call %s: finished after %s", r.c.callID, time.Since(r.since).Round(time.Second))
}

// callSession carries a call with the kiosk that answered until one side ends
// it. A callee that said it reconnects is pinged, and a socket it lost
// without an end holds the call for ResumeGrace until its next one comes.
func (r *callRun) callSession(rtp *rtpSession, first *link, l *leg) {
	r.mu.Lock()
	r.state, r.winner = "in_call", l
	reconnects := l.reconnects
	r.mu.Unlock()
	log.Printf("call %s: in call with %s", r.c.callID, l.kiosk.Name)
	voice := &callVoice{onAudio: rtp.PushFromKiosk}
	if reconnects {
		voice.ping = resumePing
	}
	k := voice.take(first)
	rtp.Start(voice.send)
	var hold *time.Timer
	var held <-chan time.Time
	defer func() {
		if hold != nil {
			hold.Stop()
		}
		log.Printf("call %s: finished after %s", r.c.callID, time.Since(r.since).Round(time.Second))
	}()
	for {
		select {
		case <-r.c.Done():
			voice.close()
			r.hangupKiosks([]*leg{l})
			return
		case ev := <-r.events:
			// A kiosk's hangup ends the call even when its audio socket hangs,
			// as it may through the relay over mobile data.
			if ev.leg == l && ev.action == "hangup" {
				log.Printf("call %s: %s hung up", r.c.callID, l.kiosk.Name)
				r.c.Hangup()
				voice.close()
				return
			}
		case conn := <-r.audio:
			if hold != nil {
				hold.Stop()
				hold, held = nil, nil
				log.Printf("call %s: %s is back", r.c.callID, l.kiosk.Name)
			} else {
				log.Printf("call %s: %s reconnected its audio", r.c.callID, l.kiosk.Name)
			}
			k = voice.use(conn)
		case <-held:
			log.Printf("call %s: %s did not come back", r.c.callID, l.kiosk.Name)
			r.c.Hangup()
			r.hangupKiosks([]*leg{l})
			return
		case <-k.ended:
			r.mu.Lock()
			reconnects = l.reconnects
			r.mu.Unlock()
			if !reconnects || !k.lost() {
				r.c.Hangup()
				return
			}
			if hold == nil {
				log.Printf("call %s: %s's audio was lost, holding the call", r.c.callID, l.kiosk.Name)
				hold = time.NewTimer(ResumeGrace)
				held = hold.C
			}
			k = &link{ended: make(chan struct{})} // waits for the next socket
		}
	}
}

// ---- callbacks from the kiosks --------------------------------------------------

// SignalHandler serves what a kiosk tells us about a call: answer, decline,
// missed or hangup, as POST /api/intercom/call/<id> with our own token.
func (m *Manager) SignalHandler() http.Handler {
	const prefix = "/api/intercom/call/"
	const audioPrefix = "/api/intercom/audio/"
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, audioPrefix) {
			m.bridgeAudio(w, req, strings.TrimPrefix(req.URL.Path, audioPrefix))
			return
		}
		if req.Method != http.MethodPost || !strings.HasPrefix(req.URL.Path, prefix) {
			http.NotFound(w, req)
			return
		}
		id := strings.TrimPrefix(req.URL.Path, prefix)
		var body struct {
			Action string     `json:"action"`
			From   resumeFrom `json:"from"`
		}
		if err := json.NewDecoder(io.LimitReader(req.Body, 1<<16)).Decode(&body); err != nil {
			http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
			return
		}
		m.mu.Lock()
		l, key := m.legs[id], m.cfg.IntercomKey
		m.mu.Unlock()
		if l == nil {
			if body.Action == "resume" {
				resumeGone(w)
				return
			}
			http.Error(w, `{"error":"no such call"}`, http.StatusNotFound)
			return
		}
		tok := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
		if body.Action == "resume" {
			m.bridgeResume(w, req, l, key, tok, body.From)
			return
		}
		if !m.ver.Verify(key, tok, id) {
			http.Error(w, `{"error":"refused"}`, http.StatusForbidden)
			return
		}
		select {
		case l.run.events <- legEvent{l, body.Action}:
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
}

// bridgeResume moves a bridge's call to where the callee is now: it changed
// network, and its signals and the audio socket go there from now on. Only
// the callee itself moves it, and only a call that rings or runs.
func (m *Manager) bridgeResume(w http.ResponseWriter, req *http.Request, l *leg, key, tok string, moved resumeFrom) {
	r := l.run
	info := l.target()
	if from, ok := m.ver.VerifyFrom(key, tok, l.id); !ok || info == nil || from != info.ID {
		http.Error(w, `{"error":"refused"}`, http.StatusForbidden)
		return
	}
	if r.br.Mode == "announce" {
		http.Error(w, `{"error":"an announcement"}`, http.StatusForbidden)
		return
	}
	host, ok := resumeHost(req, moved)
	if !ok {
		writeLineJSON(w, http.StatusBadRequest, map[string]string{"status": "invalid"})
		return
	}
	r.mu.Lock()
	state := ""
	switch {
	case r.state == "ringing" && (l.status == "ringing" || l.status == "auto"):
		state = "calling" // as the caller: the callee still rings
	case r.state == "in_call" && r.winner == l:
		state = "in_call"
	}
	if state == "" {
		r.mu.Unlock()
		resumeGone(w)
		return
	}
	if moved.TLS != l.info.CallTLS {
		r.mu.Unlock()
		writeLineJSON(w, http.StatusConflict, map[string]string{"status": "tls"})
		return
	}
	next := *l.info
	next.Host, next.CallPort = host, moved.Port
	l.info, l.reconnects = &next, true
	r.mu.Unlock()
	log.Printf("call %s: %s moved to %s", r.c.callID, l.kiosk.Name, net.JoinHostPort(host, strconv.Itoa(moved.Port)))
	writeLineJSON(w, http.StatusOK, map[string]string{"status": "resumed", "state": state})
}

// bridgeAudio takes the audio socket the callee of a bridge's call opens
// again after a resume: GET /api/intercom/audio/<id> on the signal ports.
func (m *Manager) bridgeAudio(w http.ResponseWriter, req *http.Request, id string) {
	m.mu.Lock()
	l, key := m.legs[id], m.cfg.IntercomKey
	m.mu.Unlock()
	if l == nil {
		http.Error(w, `{"error":"refused"}`, http.StatusForbidden)
		return
	}
	r := l.run
	info := l.target()
	r.mu.Lock()
	live := r.state == "in_call" && r.winner == l
	r.mu.Unlock()
	from, ok := m.ver.VerifyFrom(key, req.URL.Query().Get("token"), id)
	if !ok || !live || info == nil || from != info.ID {
		http.Error(w, `{"error":"refused"}`, http.StatusForbidden)
		return
	}
	conn, err := lineUpgrader.Upgrade(w, req, nil)
	if err != nil {
		return
	}
	select {
	case r.audio <- conn:
	default:
		conn.Close() // one is waiting already
	}
}

// ---- status and tests -----------------------------------------------------------

type AccountStatus struct {
	Bridge string `json:"bridge"`
	User   string `json:"user"`
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
}

type CallStatus struct {
	Bridge  string   `json:"bridge"`
	From    string   `json:"from"`
	State   string   `json:"state"`
	Seconds int      `json:"seconds"`
	Kiosks  []string `json:"kiosks"`
}

type Status struct {
	Accounts []AccountStatus `json:"accounts"`
	Calls    []CallStatus    `json:"calls"`
	KeySet   bool            `json:"key_set"`
}

func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := Status{KeySet: m.cfg.IntercomKey != "", Accounts: []AccountStatus{}, Calls: []CallStatus{}}
	for _, b := range m.cfg.Bridges {
		if !b.Enabled {
			continue
		}
		rs, ok := m.reg[b.User]
		if !ok {
			rs = regStatus{State: "starting"}
		}
		st.Accounts = append(st.Accounts, AccountStatus{b.Name, b.User, rs.State, rs.Detail})
	}
	for r := range m.runs {
		r.mu.Lock()
		cs := CallStatus{Bridge: r.br.Name, From: r.c.From(), State: r.state, Seconds: int(time.Since(r.since).Seconds())}
		for _, l := range r.legs {
			cs.Kiosks = append(cs.Kiosks, fmt.Sprintf("%s (%s)", l.kiosk.Name, l.status))
		}
		r.mu.Unlock()
		st.Calls = append(st.Calls, cs)
	}
	st.Calls = append(st.Calls, m.lineCallsLocked()...)
	sort.Slice(st.Calls, func(i, j int) bool { return st.Calls[i].Seconds > st.Calls[j].Seconds })
	return st
}

// TestKiosk tells whether a kiosk could be called right now.
func (m *Manager) TestKiosk(host string, port int) (string, string) {
	m.mu.Lock()
	ic := m.ic
	m.mu.Unlock()
	if ic == nil {
		return "unreachable", "not configured"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	info, err := ic.probe(ctx, host, port)
	if err != nil {
		return "unreachable", err.Error()
	}
	if why := ic.check(info); why != "" {
		return why, info.Name
	}
	return "ready", fmt.Sprintf("%s (%s, %s)", info.Name, map[bool]string{true: "TLS", false: "no TLS"}[info.CallTLS], info.ID)
}
