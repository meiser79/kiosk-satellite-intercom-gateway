package tests

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"intercom-gateway/src/gateway"
)

// postResume sends resume for a call to url, signed by from, and returns the
// HTTP code and the status it answers.
func postResume(t *testing.T, url, call, from string, port int) (int, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"action": "resume", "from": map[string]any{"port": port, "tls": false}})
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+makeToken(testKey, call, from))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct{ Status string }
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out.Status
}

// firstText reads up to the first text message on a socket: the gateway's
// talk state, which it sends as soon as it takes the socket.
func firstText(t *testing.T, ws *websocket.Conn) string {
	t.Helper()
	ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		typ, b, err := ws.ReadMessage()
		if err != nil {
			t.Fatalf("audio socket: %v", err)
		}
		if typ == websocket.TextMessage {
			return string(b)
		}
	}
}

// lineAnswered calls a line as an intercom that reconnects, lets the PBX
// answer and opens the audio socket. It returns the line's port, the PBX,
// the INVITE, the caller's server and the socket.
func lineAnswered(t *testing.T, call string) (int, *fakePBX, *msg, *callerServer, *websocket.Conn) {
	t.Helper()
	_, pbx, linePort, gwID := setupLine(t, true, "601")
	f := newCallerServer(t, lineKioskID(gwID))
	body, _ := json.Marshal(map[string]any{"call": call, "kind": "call", "from": map[string]any{
		"id": "phone-1", "name": "Pixel 9a", "address": "10.9.9.9", "port": f.port(), "tls": false, "reconnects": true}})
	req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/api/intercom/call", linePort), bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+makeToken(testKey, call, "phone-1"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	inv := challengeInvite(t, pbx)
	replyWithSDP(pbx, inv, "rt", "9\r\na=rtpmap:9 G722/8000")
	pbx.request("ACK", 3*time.Second)
	if a := f.action(5 * time.Second); a != "answer" {
		t.Fatalf("signal %q", a)
	}
	ws := dialLineAudio(t, linePort, call)
	if m := firstText(t, ws); !strings.Contains(m, `"talk"`) {
		t.Fatalf("first message %q", m)
	}
	return linePort, pbx, inv, f, ws
}

func dialLineAudio(t *testing.T, port int, call string) *websocket.Conn {
	t.Helper()
	ws, _, err := websocket.DefaultDialer.Dial(fmt.Sprintf("ws://127.0.0.1:%d/api/intercom/audio/%s?token=%s",
		port, call, makeToken(testKey, call, "phone-1")), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	return ws
}

// The line reports resume, and an intercom that said it reconnects keeps its
// call when its audio socket drops: it moves the call with resume, opens the
// socket again, and the line's signals go to its new address.
func TestLineCallIsResumed(t *testing.T) {
	linePort, pbx, inv, f, ws := lineAnswered(t, "line-resume-1")
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/api/intercom/identity", linePort))
	if err != nil {
		t.Fatal(err)
	}
	var id struct{ Resume bool }
	json.NewDecoder(resp.Body).Decode(&id)
	resp.Body.Close()
	if !id.Resume {
		t.Fatal("the line does not report resume")
	}

	ws.Close() // the Wi-Fi is gone: no end
	time.Sleep(300 * time.Millisecond)
	moved := newCallerServer(t, f.kioskID) // the intercom's server on its new path
	code, st := postResume(t, fmt.Sprintf("http://127.0.0.1:%d/api/intercom/call/line-resume-1", linePort),
		"line-resume-1", "phone-1", moved.port())
	if code != 200 || st != "resumed" {
		t.Fatalf("resume: HTTP %d %q", code, st)
	}
	ws2 := dialLineAudio(t, linePort, "line-resume-1")
	if m := firstText(t, ws2); !strings.Contains(m, `"talk"`) {
		t.Fatalf("first message %q", m)
	}

	// The PBX hangs up: the intercom hears it at its new address.
	bye := build(fmt.Sprintf("BYE sip:%s@127.0.0.1:%d SIP/2.0", pbxUser, pbx.gw.Port), [][2]string{
		{"Via", fmt.Sprintf("SIP/2.0/UDP 127.0.0.1:%d;branch=z9hG4bKbyer", pbx.port())},
		{"From", inv.get("to") + ";tag=rt"}, {"To", inv.get("from")}, {"Call-ID", inv.get("call-id")},
		{"CSeq", "2 BYE"}, {"Max-Forwards", "70"}}, nil)
	pbx.conn.WriteToUDP(bye, pbx.gw)
	pbx.wait(200, 3*time.Second)
	select {
	case a := <-moved.actions:
		if a != "hangup" {
			t.Fatalf("signal %q at the new address", a)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no hangup at the new address")
	}
}

// An intercom that does not come back loses the call after the grace
// period: the PBX gets its BYE.
func TestLineCallLostWithoutResume(t *testing.T) {
	old := gateway.ResumeGrace
	gateway.ResumeGrace = time.Second
	t.Cleanup(func() { gateway.ResumeGrace = old })
	_, pbx, inv, _, ws := lineAnswered(t, "line-resume-2")
	ws.Close()
	bye := pbx.request("BYE", 5*time.Second)
	if bye.get("call-id") != inv.get("call-id") {
		t.Fatal("BYE for another call")
	}
	pbx.conn.WriteToUDP(reply(bye, 200, "OK", "rt"), pbx.gw)
}

// The end frame ends the call at once, also for an intercom that reconnects.
func TestLineEndIsNotHeld(t *testing.T) {
	_, pbx, _, _, ws := lineAnswered(t, "line-resume-3")
	ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"end"}`))
	ws.Close()
	bye := pbx.request("BYE", 3*time.Second)
	pbx.conn.WriteToUDP(reply(bye, 200, "OK", "rt"), pbx.gw)
}

// A resume for a call that is over says so.
func TestResumeOfAnEndedCallIsGone(t *testing.T) {
	_, _, linePort, _ := setupLine(t, true, "601")
	code, st := postResume(t, fmt.Sprintf("http://127.0.0.1:%d/api/intercom/call/no-such-call", linePort),
		"no-such-call", "phone-1", 2331)
	if code != 404 || st != "gone" {
		t.Fatalf("HTTP %d %q", code, st)
	}
}

// A bridge calls an intercom that reconnects: the call says the gateway
// takes resume, and when the intercom's audio socket drops, the intercom
// moves the call, opens its audio socket to the gateway, and the call goes
// on until the PBX hangs up, which the intercom hears at its new address.
func TestBridgeCallIsResumed(t *testing.T) {
	k := newFakeKiosk(t, testKey, "reconnects")
	_, pbx := setup(t, testKey, k)
	pbx.invite("call-r@pbx")
	var in invite
	select {
	case in = <-k.invites:
	case <-time.After(5 * time.Second):
		t.Fatal("no call")
	}
	if in.from["resume"] != true {
		t.Fatalf("the call does not say resume: %v", in.from)
	}
	ok := pbx.wait(200, 8*time.Second)
	toTag := param(ok.get("to"), "tag")
	pbx.send("ACK", "call-r@pbx", 1, toTag, nil)
	var first *websocket.Conn
	select {
	case first = <-k.conns:
	case <-time.After(5 * time.Second):
		t.Fatal("no audio socket")
	}
	first.Close() // the intercom's Wi-Fi is gone
	time.Sleep(300 * time.Millisecond)

	gw := fmt.Sprintf("127.0.0.1:%v", in.from["port"])
	code, st := postResume(t, "http://"+gw+"/api/intercom/call/"+in.call, in.call, "kiosk-reconnects", k.port())
	if code != 200 || st != "resumed" {
		t.Fatalf("resume: HTTP %d %q", code, st)
	}
	// Someone else's token moves nothing.
	if code, _ := postResume(t, "http://"+gw+"/api/intercom/call/"+in.call, in.call, "kiosk-other", k.port()); code != 403 {
		t.Fatalf("resume by another: HTTP %d", code)
	}
	ws, _, err := websocket.DefaultDialer.Dial("ws://"+gw+"/api/intercom/audio/"+in.call+"?token="+
		makeToken(testKey, in.call, "kiosk-reconnects"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	if m := firstText(t, ws); !strings.Contains(m, `"talk"`) {
		t.Fatalf("first message %q", m)
	}

	pbx.send("BYE", "call-r@pbx", 2, toTag, nil)
	deadline := time.After(5 * time.Second)
	for {
		select {
		case a := <-k.signals:
			if a == "hangup" {
				return
			}
		case <-deadline:
			t.Fatal("no hangup after the resume")
		}
	}
}

// A callee that does not say it reconnects ends the call when its socket
// drops, as before.
func TestBridgeCallWithoutReconnectsEnds(t *testing.T) {
	k := newFakeKiosk(t, testKey, "answer")
	_, pbx := setup(t, testKey, k)
	pbx.invite("call-n@pbx")
	ok := pbx.wait(200, 8*time.Second)
	pbx.send("ACK", "call-n@pbx", 1, param(ok.get("to"), "tag"), nil)
	var first *websocket.Conn
	select {
	case first = <-k.conns:
	case <-time.After(5 * time.Second):
		t.Fatal("no audio socket")
	}
	first.Close()
	bye := pbx.request("BYE", 3*time.Second)
	pbx.conn.WriteToUDP(reply(bye, 200, "OK", param(ok.get("to"), "tag")), pbx.gw)
}
