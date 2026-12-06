package tests

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"ks-intercom-gateway/src/gateway"
)

// setupLine starts a gateway with one line, "Mama", calling ext from the
// bridge's account, and returns it, the PBX, the line's port and the
// gateway's id.
func setupLine(t *testing.T, on bool, ext string) (*gateway.Manager, *fakePBX, int, string) {
	t.Helper()
	mgr, pbx, ports, gwID := setupLines(t, gateway.Line{ID: "l1", Name: "Mama", Enabled: on, Bridge: "b1", Number: ext})
	return mgr, pbx, ports[0], gwID
}

// lineKioskID is the kiosk id of setupLine's line.
func lineKioskID(gwID string) string { return gateway.LineID(gwID, "l1") }

// setupLines starts a gateway with these lines, each served on a port of its
// own, and returns it, the PBX, the lines' ports and the gateway's id.
func setupLines(t *testing.T, lines ...gateway.Line) (*gateway.Manager, *fakePBX, []int, string) {
	t.Helper()
	pbx := newFakePBX(t)
	store, err := gateway.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr := gateway.NewManager(store, 0, 0)
	t.Cleanup(mgr.Close)
	var ports []int
	for i := range lines {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
		lines[i].Port = ln.Addr().(*net.TCPAddr).Port
		ports = append(ports, lines[i].Port)
		go http.Serve(ln, mgr.LineHandler(lines[i].ID))
	}
	cfg, err := store.Update(gateway.Config{
		IntercomKey: testKey,
		SIP: gateway.SIPConfig{Server: fmt.Sprintf("127.0.0.1:%d", pbx.port()), LocalIP: "127.0.0.1",
			LocalPort: freeUDP(t), RTPMin: 21200, RTPMax: 21300, RingTimeout: 10},
		Lines: lines,
		Bridges: []gateway.Bridge{{ID: "b1", Name: "Test", Enabled: true, User: pbxUser, Password: pbxPass, Mode: "ring",
			Kiosks: []gateway.Kiosk{{Name: "Flur", Host: "127.0.0.1", Port: 1}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Reload(cfg); err != nil {
		t.Fatal(err)
	}
	select {
	case <-pbx.regd:
	case <-time.After(5 * time.Second):
		t.Fatal("gateway did not register")
	}
	return mgr, pbx, ports, cfg.GatewayID
}

// callerServer is the calling intercom's server: it takes the line's signals
// and checks that they come from the line.
type callerServer struct {
	t       *testing.T
	srv     *httptest.Server
	actions chan string
	kioskID string
}

func newCallerServer(t *testing.T, kioskID string) *callerServer {
	f := &callerServer{t: t, actions: make(chan string, 8), kioskID: kioskID}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if from := tokenFrom(tok); from != kioskID {
			t.Errorf("signal signed by %q, not the line", from)
		}
		var b struct{ Action string }
		_ = json.NewDecoder(r.Body).Decode(&b)
		f.actions <- b.Action
		w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *callerServer) port() int { return f.srv.Listener.Addr().(*net.TCPAddr).Port }

func (f *callerServer) action(d time.Duration) string {
	f.t.Helper()
	select {
	case a := <-f.actions:
		return a
	case <-time.After(d):
		f.t.Fatal("no signal from the line")
		return ""
	}
}

// tokenFrom reads who a token says it is from, without checking it.
func tokenFrom(tok string) string {
	p := strings.Split(tok, ".")[0]
	raw, _ := base64.URLEncoding.DecodeString(p)
	var c struct{ From string }
	_ = json.Unmarshal(raw, &c)
	return c.From
}

// callLine calls the line as an intercom with id "phone-1" and returns
// the status it answers.
func callLine(t *testing.T, linePort int, call string, f *callerServer) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"call": call, "kind": "call", "from": map[string]any{
		"id": "phone-1", "name": "Pixel 9a", "address": "10.9.9.9", "port": f.port(), "tls": false}})
	req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/api/intercom/call", linePort), bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+makeToken(testKey, call, "phone-1"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct{ Status string }
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out.Status
}

func signalLine(t *testing.T, linePort int, call, action string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/api/intercom/call/%s", linePort, call),
		strings.NewReader(`{"action":"`+action+`"}`))
	req.Header.Set("Authorization", "Bearer "+makeToken(testKey, call, "phone-1"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("%s: HTTP %d", action, resp.StatusCode)
	}
}

// challengeInvite answers the gateway's first INVITE with a 401, as Asterisk
// does, and returns the second, which must carry the account's credentials.
func challengeInvite(t *testing.T, pbx *fakePBX) *msg {
	t.Helper()
	inv := pbx.request("INVITE", 5*time.Second)
	pbx.conn.WriteToUDP(reply(inv, 401, "Unauthorized", "chal",
		[2]string{"WWW-Authenticate", fmt.Sprintf(`Digest realm="%s", nonce="%s", algorithm=MD5, qop="auth"`, pbxRealm, pbxNonce)}), pbx.gw)
	if ack := pbx.request("ACK", 3*time.Second); ack.get("call-id") != inv.get("call-id") {
		t.Fatal("the 401 was not acknowledged")
	}
	inv2 := pbx.request("INVITE", 5*time.Second)
	if !digestOK(inv2.get("authorization"), "INVITE", pbxUser, pbxPass, pbxRealm, pbxNonce) {
		t.Fatalf("INVITE without valid credentials: %q", inv2.get("authorization"))
	}
	return inv2
}

// replyWithSDP is a 200 OK to an INVITE with our media.
func replyWithSDP(pbx *fakePBX, inv *msg, toTag, media string) {
	var h [][2]string
	for _, v := range inv.all("via") {
		h = append(h, [2]string{"Via", v})
	}
	h = append(h, [2]string{"From", inv.get("from")}, [2]string{"To", inv.get("to") + ";tag=" + toTag},
		[2]string{"Call-ID", inv.get("call-id")}, [2]string{"CSeq", inv.get("cseq")},
		[2]string{"Contact", fmt.Sprintf("<sip:pbx@127.0.0.1:%d>", pbx.port())},
		[2]string{"Content-Type", "application/sdp"})
	sdp := fmt.Sprintf("v=0\r\no=- 7 7 IN IP4 127.0.0.1\r\ns=-\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\nm=audio %d RTP/AVP %s\r\n", pbx.rtpPort(), media)
	pbx.conn.WriteToUDP(build("SIP/2.0 200 OK", h, []byte(sdp)), pbx.gw)
}

// An intercom calls a line: the gateway calls the number from the
// bridge's account, answers the intercom once the PBX answers, and what the
// intercom says comes back through the PBX. The intercom's hangup ends the
// SIP call.
func TestLineCallsThePBX(t *testing.T) {
	mgr, pbx, linePort, gwID := setupLine(t, true, "601")
	kioskID := lineKioskID(gwID)

	// The identity: a kiosk on the gateway's intercom port, without TLS.
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/api/intercom/identity", linePort))
	if err != nil {
		t.Fatal(err)
	}
	var id struct {
		ID       string
		Name     string
		Enabled  bool
		Key      string
		Endpoint struct {
			Port int
			TLS  bool
		}
	}
	json.NewDecoder(resp.Body).Decode(&id)
	resp.Body.Close()
	if id.ID != kioskID || id.Name != "Mama" || !id.Enabled || id.Key != fingerprint(testKey) || id.Endpoint.Port != linePort || id.Endpoint.TLS {
		t.Fatalf("identity %+v", id)
	}
	// The intercoms in the tunnel get it in their list.
	listed := false
	for _, k := range mgr.Relay().Kiosks() {
		listed = listed || k.ID == kioskID && k.Port == linePort
	}
	if !listed {
		t.Fatalf("line not in the relay's list: %+v", mgr.Relay().Kiosks())
	}

	f := newCallerServer(t, kioskID)
	if st := callLine(t, linePort, "line-call-1", f); st != "ringing" {
		t.Fatalf("status %q", st)
	}

	inv := challengeInvite(t, pbx)
	if !strings.HasPrefix(inv.ruri(), "sip:601@") {
		t.Fatalf("dialed %s", inv.ruri())
	}
	if !strings.HasPrefix(inv.get("from"), `"Pixel 9a" <sip:`+pbxUser+"@") {
		t.Fatalf("From %q", inv.get("from"))
	}
	gwMedia := mediaAddr(inv)
	pbx.conn.WriteToUDP(reply(inv, 100, "Trying", ""), pbx.gw)
	replyWithSDP(pbx, inv, "answertag", "0\r\na=rtpmap:0 PCMU/8000")
	ack := pbx.request("ACK", 3*time.Second)
	if param(ack.get("to"), "tag") != "answertag" || !strings.HasPrefix(ack.ruri(), "sip:pbx@") {
		t.Fatalf("ACK %s, To %s", ack.start, ack.get("to"))
	}
	if a := f.action(5 * time.Second); a != "answer" {
		t.Fatalf("signal %q", a)
	}

	// The PBX sends every packet back where it came from.
	go func() {
		buf := make([]byte, 2048)
		for {
			pbx.rtp.SetReadDeadline(time.Now().Add(5 * time.Second))
			n, _, err := pbx.rtp.ReadFromUDP(buf)
			if err != nil {
				return
			}
			pbx.rtp.WriteToUDP(buf[:n], gwMedia)
		}
	}()

	ws, _, err := websocket.DefaultDialer.Dial(fmt.Sprintf("ws://127.0.0.1:%d/api/intercom/audio/line-call-1?token=%s",
		linePort, makeToken(testKey, "line-call-1", "phone-1")), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	go func() { // 2 s of 440 Hz in 80 ms frames, in real time
		for i := 0; i < 25; i++ {
			fr := make([]int16, kioskFrame)
			for j := range fr {
				fr[j] = int16(8000 * math.Sin(2*math.Pi*440*float64(i*kioskFrame+j)/16000))
			}
			if ws.WriteMessage(websocket.BinaryMessage, pcm16(fr)) != nil {
				return
			}
			time.Sleep(80 * time.Millisecond)
		}
	}()
	var heard []int16
	ws.SetReadDeadline(time.Now().Add(4 * time.Second))
	for len(heard) < 16000 {
		typ, b, err := ws.ReadMessage()
		if err != nil {
			t.Fatalf("audio socket: %v after %d samples", err, len(heard))
		}
		if typ == websocket.BinaryMessage {
			heard = append(heard, samples(b)...)
		}
	}
	if l := level(heard[len(heard)-8000:], 440, 16000); l < 2000 {
		t.Fatalf("level %.0f, want the tone back", l)
	}

	signalLine(t, linePort, "line-call-1", "hangup")
	bye := pbx.request("BYE", 3*time.Second)
	if param(bye.get("to"), "tag") != "answertag" || bye.get("call-id") != inv.get("call-id") {
		t.Fatalf("BYE %s, To %s", bye.start, bye.get("to"))
	}
	pbx.conn.WriteToUDP(reply(bye, 200, "OK", ""), pbx.gw)
}

// The PBX refuses the extension: the intercom hears it declined, and the
// refusal is acknowledged.
func TestLinePBXRefuses(t *testing.T) {
	_, pbx, linePort, gwID := setupLine(t, true, "600")
	f := newCallerServer(t, lineKioskID(gwID))
	if st := callLine(t, linePort, "line-call-2", f); st != "ringing" {
		t.Fatalf("status %q", st)
	}
	inv := challengeInvite(t, pbx)
	pbx.conn.WriteToUDP(reply(inv, 404, "Not Found", "nf"), pbx.gw)
	if ack := pbx.request("ACK", 3*time.Second); param(ack.get("to"), "tag") != "nf" {
		t.Fatalf("ACK To %s", ack.get("to"))
	}
	if a := f.action(5 * time.Second); a != "decline" {
		t.Fatalf("signal %q", a)
	}
}

// The intercom hangs up while the PBX still rings: the INVITE is cancelled.
func TestLineCancelWhileRinging(t *testing.T) {
	_, pbx, linePort, gwID := setupLine(t, true, "601")
	f := newCallerServer(t, lineKioskID(gwID))
	callLine(t, linePort, "line-call-3", f)
	inv := challengeInvite(t, pbx)
	pbx.conn.WriteToUDP(reply(inv, 180, "Ringing", "rt"), pbx.gw)
	time.Sleep(200 * time.Millisecond)
	signalLine(t, linePort, "line-call-3", "hangup")
	cancel := pbx.request("CANCEL", 3*time.Second)
	if cancel.get("call-id") != inv.get("call-id") || topVia(cancel) != topVia(inv) {
		t.Fatal("CANCEL is not in the INVITE's transaction")
	}
	pbx.conn.WriteToUDP(reply(cancel, 200, "OK", "rt"), pbx.gw)
	pbx.conn.WriteToUDP(reply(inv, 487, "Request Terminated", "rt"), pbx.gw)
	pbx.request("ACK", 3*time.Second)
	// The intercom hung up itself: it is told nothing more.
	select {
	case a := <-f.actions:
		t.Fatalf("signal %q after the intercom's own hangup", a)
	case <-time.After(300 * time.Millisecond):
	}
}

// The PBX hangs up: the
// intercom is told and its audio socket ends.
func TestLinePBXHangsUp(t *testing.T) {
	_, pbx, linePort, gwID := setupLine(t, true, "601")
	f := newCallerServer(t, lineKioskID(gwID))
	callLine(t, linePort, "line-call-6", f)
	inv := challengeInvite(t, pbx)
	replyWithSDP(pbx, inv, "bt", "9\r\na=rtpmap:9 G722/8000")
	pbx.request("ACK", 3*time.Second)
	if a := f.action(5 * time.Second); a != "answer" {
		t.Fatalf("signal %q", a)
	}
	ws, _, err := websocket.DefaultDialer.Dial(fmt.Sprintf("ws://127.0.0.1:%d/api/intercom/audio/line-call-6?token=%s",
		linePort, makeToken(testKey, "line-call-6", "phone-1")), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	time.Sleep(200 * time.Millisecond)
	ack := build(fmt.Sprintf("BYE sip:%s@127.0.0.1:%d SIP/2.0", pbxUser, pbx.gw.Port), [][2]string{
		{"Via", fmt.Sprintf("SIP/2.0/UDP 127.0.0.1:%d;branch=z9hG4bKbye1", pbx.port())},
		{"From", inv.get("to") + ";tag=bt"}, {"To", inv.get("from")}, {"Call-ID", inv.get("call-id")},
		{"CSeq", "2 BYE"}, {"Max-Forwards", "70"}}, nil)
	pbx.conn.WriteToUDP(ack, pbx.gw)
	if ok := pbx.wait(200, 3*time.Second); !strings.HasSuffix(ok.get("cseq"), "BYE") {
		t.Fatalf("answer to the BYE: %s %s", ok.start, ok.get("cseq"))
	}
	if a := f.action(5 * time.Second); a != "hangup" {
		t.Fatalf("signal %q", a)
	}
	ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		if _, _, err := ws.ReadMessage(); err != nil {
			break
		}
	}
}

func topVia(m *msg) string { return m.get("via") }

// Off, it is no kiosk at all, and a wrong key gets nowhere.
func TestLineOffAndKey(t *testing.T) {
	mgr, _, linePort, gwID := setupLine(t, false, "601")
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/api/intercom/identity", linePort))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("identity while off: HTTP %d", resp.StatusCode)
	}
	for _, k := range mgr.Relay().Kiosks() {
		if k.ID == lineKioskID(gwID) {
			t.Fatal("line listed while off")
		}
	}
	f := newCallerServer(t, lineKioskID(gwID))
	if st := callLine(t, linePort, "line-call-4", f); st != "off" {
		t.Fatalf("status while off %q", st)
	}

	body := `{"call":"line-call-5","kind":"call","from":{"id":"phone-1","name":"x","port":1}}`
	req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/api/intercom/call", linePort), strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+makeToken("another-key", "line-call-5", "phone-1"))
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("wrong key: HTTP %d", resp.StatusCode)
	}
}

// A line needs a name, and when it is on a bridge that is on and a number a
// SIP URI can take.
func TestLineConfigValidation(t *testing.T) {
	store, err := gateway.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	br := []gateway.Bridge{{ID: "b1", Name: "Haus", Enabled: true, User: "200",
		Kiosks: []gateway.Kiosk{{Name: "Flur", Host: "10.0.0.1"}}}}
	sip := gateway.SIPConfig{Server: "pbx", RTPMin: 10000, RTPMax: 10100}
	for _, c := range []struct {
		line gateway.Line
		ok   bool
	}{
		{gateway.Line{Name: "Mama", Enabled: true, Bridge: "b1", Number: "601"}, true},
		{gateway.Line{Name: "Mama", Enabled: true, Bridge: "b1", Number: "0301234567"}, true},
		{gateway.Line{Name: "Mama", Enabled: true, Bridge: "nope", Number: "601"}, false},
		{gateway.Line{Name: "Mama", Enabled: true, Bridge: "b1", Number: ""}, false},
		{gateway.Line{Name: "Mama", Enabled: true, Bridge: "b1", Number: "43@evil"}, false},
		{gateway.Line{Name: "", Enabled: true, Bridge: "b1", Number: "601"}, false},
		{gateway.Line{Name: "Off", Enabled: false}, true},
		{gateway.Line{Name: "Mama", Enabled: true, Bridge: "b1", Number: "601", Port: 2340}, false}, // in the relay's range
	} {
		_, err := store.Update(gateway.Config{SIP: sip, Bridges: br, Lines: []gateway.Line{c.line}})
		if (err == nil) != c.ok {
			t.Errorf("%+v: %v", c.line, err)
		}
	}
	two := []gateway.Line{{Name: "A", Port: 2400}, {Name: "B", Port: 2401}}
	if _, err := store.Update(gateway.Config{SIP: sip, Bridges: br, Lines: two}); err == nil {
		t.Error("two lines sharing a port")
	}
	if _, err := store.Update(gateway.Config{SIP: sip, Bridges: br, Lines: []gateway.Line{{Name: "A"}, {Name: "a"}}}); err == nil {
		t.Error("two lines with one name")
	}
}

// New lines get the first free pair of ports right after the relay's range
// and keep them; when the range changes, all lines move to right after it,
// past the gateway's own ports.
func TestLinePorts(t *testing.T) {
	store, err := gateway.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := store.Update(gateway.Config{Lines: []gateway.Line{{Name: "A"}, {Name: "B", Port: 2350}, {Name: "C"}}})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, l := range cfg.Lines {
		got[l.Name] = l.Port
		if l.ID == "" {
			t.Errorf("line %q without id", l.Name)
		}
	}
	if got["A"] != 2352 || got["B"] != 2350 || got["C"] != 2354 {
		t.Fatalf("ports %v", got)
	}
	cfg, err = store.Update(gateway.Config{Relay: gateway.RelayConfig{PortMin: 2340, PortMax: 2359},
		Lines: []gateway.Line{{Name: "D"}}})
	if err != nil {
		t.Fatal(err)
	}
	if p := cfg.Lines[0].Port; p != 2360 {
		t.Fatalf("port %d past the relay's range 2340-2359", p)
	}
	// Saved again with the same range: the line keeps its port.
	cfg, err = store.Update(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if p := cfg.Lines[0].Port; p != 2360 {
		t.Fatalf("port %d after saving again, want 2360", p)
	}
	cfg.Relay = gateway.RelayConfig{PortMin: 3000, PortMax: 3019}
	cfg.Lines = append(cfg.Lines, gateway.Line{Name: "E", Port: 2362})
	cfg, err = store.Update(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if a, b := cfg.Lines[0].Port, cfg.Lines[1].Port; a != 3020 || b != 3022 {
		t.Fatalf("ports %d, %d after the relay moved to 3000-3019", a, b)
	}
	cfg.Relay = gateway.RelayConfig{PortMin: 2300, PortMax: 2324}
	cfg, err = store.Update(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if a := cfg.Lines[0].Port; a != 2327 {
		t.Fatalf("port %d after the relay moved to 2300-2324, want 2327 past the gateway's 2325 and 2326", a)
	}
}

// Each line dials its own number, as the port the call comes in at says.
func TestLinesDialTheirOwnNumber(t *testing.T) {
	_, pbx, ports, gwID := setupLines(t,
		gateway.Line{ID: "l1", Name: "Büro", Enabled: true, Bridge: "b1", Number: "601"},
		gateway.Line{ID: "l2", Name: "Mama", Enabled: true, Bridge: "b1", Number: "0301234567"})
	for i, want := range []string{"601", "0301234567"} {
		id := []string{"l1", "l2"}[i]
		f := newCallerServer(t, gateway.LineID(gwID, id))
		call := fmt.Sprintf("line-call-%d", i)
		if st := callLine(t, ports[i], call, f); st != "ringing" {
			t.Fatalf("%s: status %q", want, st)
		}
		inv := challengeInvite(t, pbx)
		if !strings.HasPrefix(inv.ruri(), "sip:"+want+"@") {
			t.Fatalf("line %s dialed %q", id, inv.ruri())
		}
		if !strings.Contains(inv.get("from"), "sip:"+pbxUser+"@") {
			t.Fatalf("line %s calls from %q, not the bridge's account", id, inv.get("from"))
		}
		pbx.conn.WriteToUDP(reply(inv, 180, "Ringing", "rt"), pbx.gw)
		time.Sleep(200 * time.Millisecond)
		signalLine(t, ports[i], call, "hangup")
		cancel := pbx.request("CANCEL", 3*time.Second)
		pbx.conn.WriteToUDP(reply(cancel, 200, "OK", "rt"), pbx.gw)
		pbx.conn.WriteToUDP(reply(inv, 487, "Request Terminated", "rt"), pbx.gw)
		pbx.request("ACK", 3*time.Second)
	}
}

// Through the relay, each intercom gets the line's endpoint for its own
// TLS setting, also while another intercom in the tunnel has the other one.
func TestLineIdentityThroughTheRelayPerIntercom(t *testing.T) {
	mgr, _, linePort, _ := setupLine(t, true, "601")
	mgr.Relay().SetPorts(0, 0)
	srv := httptest.NewServer(http.HandlerFunc(mgr.Relay().ServeHTTP))
	t.Cleanup(srv.Close)
	url := "ws" + strings.TrimPrefix(srv.URL, "http")

	join := func(id string, tls bool) *fakeIntercom {
		c, _, err := websocket.DefaultDialer.Dial(url, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		if err := c.WriteJSON(map[string]any{"type": "hello", "id": id, "name": id, "version": "test",
			"tls": tls, "token": makeToken(testKey, "relay", id)}); err != nil {
			t.Fatal(err)
		}
		p := &fakeIntercom{t: t, c: c}
		if w := p.control(); w["type"] != "welcome" {
			t.Fatalf("%s: %v", id, w)
		}
		return p
	}
	// The next frame, past the kiosk lists another intercom's coming sends.
	frame := func(p *fakeIntercom) (byte, uint32, string) {
		for {
			_ = p.c.SetReadDeadline(time.Now().Add(10 * time.Second))
			kind, msg, err := p.c.ReadMessage()
			if err != nil {
				t.Fatal(err)
			}
			if kind == websocket.BinaryMessage && len(msg) >= 5 && msg[0] != tAck {
				return msg[0], uint32(msg[1])<<24 | uint32(msg[2])<<16 | uint32(msg[3])<<8 | uint32(msg[4]), string(msg[5:])
			}
		}
	}
	identity := func(p *fakeIntercom) map[string]any {
		p.send(tOpen, 1, net.JoinHostPort("127.0.0.1", fmt.Sprint(linePort)))
		if kind, id, why := frame(p); kind != tOpened || id != 1 {
			t.Fatalf("open: frame %d, stream %d, %q", kind, id, why)
		}
		p.send(tData, 1, "GET /api/intercom/identity HTTP/1.1\r\nHost: gw\r\nConnection: close\r\n\r\n")
		got := ""
		for !strings.Contains(got, "}") {
			kind, id, b := frame(p)
			if kind != tData || id != 1 {
				t.Fatalf("identity: frame %d, stream %d (%q so far)", kind, id, got)
			}
			got += b
		}
		var d map[string]any
		if err := json.Unmarshal([]byte(got[strings.Index(got, "{"):strings.LastIndex(got, "}")+1]), &d); err != nil {
			t.Fatalf("identity %q: %v", got, err)
		}
		return d["endpoint"].(map[string]any)
	}
	secure := join("intercom-tls", true)
	plain := join("intercom-plain", false)
	if e := identity(plain); e["tls"] != false || e["port"] != float64(linePort) {
		t.Fatalf("plain intercom: endpoint %v", e)
	}
	if e := identity(secure); e["tls"] != true || e["port"] != float64(linePort+1) {
		t.Fatalf("TLS intercom: endpoint %v", e)
	}
}

// The gateway listens on the ports of the lines that are on, and closes a
// line's ports once it is turned off.
func TestLinePortsOpenAndClose(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	store, err := gateway.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr := gateway.NewManager(store, 0, 0)
	mgr.ServeLines(nil)
	t.Cleanup(mgr.Close)
	set := func(on bool) {
		cfg, err := store.Update(gateway.Config{IntercomKey: testKey,
			SIP: gateway.SIPConfig{Server: "pbx", RTPMin: 10000, RTPMax: 10100},
			Bridges: []gateway.Bridge{{ID: "b1", Name: "Haus", Enabled: true, User: "200",
				Kiosks: []gateway.Kiosk{{Name: "Flur", Host: "10.0.0.1"}}}},
			Lines: []gateway.Line{{ID: "l1", Name: "Mama", Enabled: on, Bridge: "b1", Number: "0301234567", Port: port}}})
		if err != nil {
			t.Fatal(err)
		}
		_ = mgr.Reload(cfg) // no PBX here: the SIP side fails, the lines' ports do not depend on it
	}
	identity := func() (string, error) {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/api/intercom/identity", port))
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		var d struct{ ID, Name string }
		_ = json.NewDecoder(resp.Body).Decode(&d)
		return d.Name, nil
	}
	set(true)
	if name, err := identity(); err != nil || name != "Mama" {
		t.Fatalf("line on: %q, %v", name, err)
	}
	set(false)
	if _, err := identity(); err == nil {
		t.Fatal("the line's port is still open while it is off")
	}
}
