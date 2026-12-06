package tests

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// The ack frame, as docs/Relay.md spells it.
const tAck = 5

// dialResume opens a tunnel: resume "" for a new one, a session takes over
// the tunnel, got says what arrived per stream.
func dialResume(t *testing.T, url, resume string, got map[string]uint64) (*fakeIntercom, map[string]any) {
	t.Helper()
	c, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	hello := map[string]any{"type": "hello", "id": "intercom-1", "name": "Pixel", "version": "test",
		"token": makeToken(relayKey, "relay", "intercom-1"), "resume": resume}
	if got != nil {
		hello["got"] = got
	}
	if err := c.WriteJSON(hello); err != nil {
		t.Fatal(err)
	}
	p := &fakeIntercom{t: t, c: c, acks: true}
	return p, p.control()
}

// readData reads the stream's data until want has arrived; acks are noted.
func (p *fakeIntercom) readData(id uint32, want string) (acks []uint64) {
	p.t.Helper()
	got := ""
	for got != want {
		kind, sid, b := p.frame()
		switch {
		case kind == tAck && sid == id:
			acks = append(acks, binary.BigEndian.Uint64([]byte(b)))
		case kind == tData && sid == id:
			got += b
			if !strings.HasPrefix(want, got) {
				p.t.Fatalf("stream %d: got %q, want %q", id, got, want)
			}
		default:
			p.t.Fatalf("frame %d for stream %d (%q so far)", kind, sid, got)
		}
	}
	return acks
}

// broken cuts the intercom's connection without a close, as a lost network does.
func (p *fakeIntercom) broken() {
	_ = p.c.UnderlyingConn().Close()
}

// openEcho opens stream 1 to the echo kiosk.
func openEcho(t *testing.T, p *fakeIntercom, host string, port int) {
	t.Helper()
	p.send(tOpen, 1, net.JoinHostPort(host, strconv.Itoa(port)))
	if kind, id, _ := p.frame(); kind != tOpened || id != 1 {
		t.Fatalf("open: frame %d for stream %d", kind, id)
	}
}

// A tunnel that breaks keeps its streams: the intercom comes back with its
// session, learns what arrived, and gets again what it missed.
func TestRelayResumesABrokenTunnel(t *testing.T) {
	host, port := echoKiosk(t)
	url, relay := relayGatewayRelay(t, host, port, 0, 0)
	relay.SetResume(3 * time.Second)
	p, welcome := dialResume(t, url, "", nil)
	session, _ := welcome["session"].(string)
	if len(session) < 32 {
		t.Fatalf("welcome: %v", welcome)
	}
	before := relay.Intercoms()[0].Port
	openEcho(t, p, host, port)
	p.send(tData, 1, "hello")
	p.readData(1, "hello")

	// The kiosk's answer to this goes out while the tunnel is gone.
	p.send(tData, 1, "world")
	time.Sleep(200 * time.Millisecond)
	p.broken()
	time.Sleep(300 * time.Millisecond)
	if n := len(relay.Intercoms()); n != 1 {
		t.Fatalf("%d intercoms listed while the tunnel waits", n)
	}

	q, back := dialResume(t, url, session, map[string]uint64{"1": 5})
	if back["resumed"] != true || back["session"] != session {
		t.Fatalf("welcome on resume: %v", back)
	}
	if got, _ := back["got"].(map[string]any); got["1"] != float64(10) {
		t.Fatalf("got: %v", back["got"])
	}
	q.readData(1, "world")
	q.send(tData, 1, "again")
	q.readData(1, "again")
	if is := relay.Intercoms(); len(is) != 1 || is[0].Port != before {
		t.Fatalf("after resume: %+v, port was %d", is, before)
	}
}

// The intercom may come back before the gateway noticed the old connection
// break: the new one takes over and the old one is closed.
func TestRelayResumeTakesOverAnOpenTunnel(t *testing.T) {
	host, port := echoKiosk(t)
	url, relay := relayGatewayRelay(t, host, port, 0, 0)
	p, welcome := dialResume(t, url, "", nil)
	openEcho(t, p, host, port)
	p.send(tData, 1, "hello")
	p.readData(1, "hello")

	q, back := dialResume(t, url, welcome["session"].(string), map[string]uint64{"1": 5})
	if back["resumed"] != true {
		t.Fatalf("welcome on resume: %v", back)
	}
	_ = p.c.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		if _, _, err := p.c.ReadMessage(); err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				t.Fatal("the old connection is still open")
			}
			break
		}
	}
	q.send(tData, 1, "again")
	q.readData(1, "again")
	if n := len(relay.Intercoms()); n != 1 {
		t.Fatalf("%d intercoms listed", n)
	}
}

// After the resume time the session is gone: the intercom gets an ordinary
// welcome and the kiosks' connections are closed.
func TestRelayResumeTooLate(t *testing.T) {
	host, port := echoKiosk(t)
	url, relay := relayGatewayRelay(t, host, port, 0, 0)
	relay.SetResume(200 * time.Millisecond)
	p, welcome := dialResume(t, url, "", nil)
	openEcho(t, p, host, port)
	p.broken()
	deadline := time.Now().Add(3 * time.Second)
	for len(relay.Intercoms()) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("still listed after the resume time")
		}
		time.Sleep(20 * time.Millisecond)
	}
	_, back := dialResume(t, url, welcome["session"].(string), map[string]uint64{"1": 0})
	if back["resumed"] == true || back["session"] == welcome["session"] || back["session"] == nil {
		t.Fatalf("welcome: %v", back)
	}
}

// An intercom that closes its tunnel on purpose is not waited for.
func TestRelayNoWaitAfterAClose(t *testing.T) {
	host, port := echoKiosk(t)
	url, relay := relayGatewayRelay(t, host, port, 0, 0)
	relay.SetResume(10 * time.Second)
	p, _ := dialResume(t, url, "", nil)
	_ = p.c.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "paused"))
	deadline := time.Now().Add(2 * time.Second)
	for len(relay.Intercoms()) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("still listed after a close")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The gateway acknowledges what arrives, so the intercom can let it go.
func TestRelayAcknowledges(t *testing.T) {
	host, port := echoKiosk(t)
	url, _ := relayGatewayRelay(t, host, port, 0, 0)
	p, _ := dialResume(t, url, "", nil)
	openEcho(t, p, host, port)
	chunk := strings.Repeat("x", 30000)
	want := ""
	for i := 0; i < 3; i++ {
		p.send(tData, 1, chunk)
		want += chunk
	}
	acks := p.readData(1, want)
	// The ack after 64 KB may come before or after the echo; the one a second
	// later says all.
	for len(acks) == 0 || acks[len(acks)-1] < uint64(len(want)) {
		kind, id, b := p.frame()
		if kind != tAck || id != 1 {
			t.Fatalf("frame %d for stream %d", kind, id)
		}
		acks = append(acks, binary.BigEndian.Uint64([]byte(b)))
	}
	if acks[len(acks)-1] != uint64(len(want)) {
		t.Fatalf("acks: %v", acks)
	}
}

// A kiosk's call to the intercom, on port P, goes on after the tunnel broke:
// what the kiosk sent meanwhile arrives, and the kiosk saw no close.
func TestRelayResumesAKiosksCall(t *testing.T) {
	host, port := echoKiosk(t)
	url, relay := relayGatewayRelay(t, host, port, 0, 0)
	relay.SetResume(3 * time.Second)
	p, welcome := dialResume(t, url, "", nil)
	kiosk, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(welcome["port"].(float64)))))
	if err != nil {
		t.Fatal(err)
	}
	defer kiosk.Close()
	kind, id, _ := p.frame()
	if kind != tOpen {
		t.Fatalf("frame %d", kind)
	}
	p.send(tOpened, id, "")
	_, _ = kiosk.Write([]byte("ring"))
	p.readData(id, "ring")

	p.broken()
	time.Sleep(200 * time.Millisecond)
	_, _ = kiosk.Write([]byte("voice"))
	time.Sleep(200 * time.Millisecond)

	q, back := dialResume(t, url, welcome["session"].(string), map[string]uint64{strconv.Itoa(int(id)): 4})
	if back["resumed"] != true {
		t.Fatalf("welcome on resume: %v", back)
	}
	q.readData(id, "voice")
	q.send(tData, id, "answer")
	buf := make([]byte, 16)
	_ = kiosk.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, err := io.ReadAtLeast(kiosk, buf, len("answer"))
	if err != nil || string(buf[:n]) != "answer" {
		t.Fatalf("kiosk got %q, %v", buf[:n], err)
	}
}

// A kiosk that answers and closes while the tunnel waits for the intercom:
// after the resume the intercom gets the answer and then the close.
func TestRelayResumeKeepsAKiosksLastBytes(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		b := make([]byte, 1)
		if _, err := c.Read(b); err == nil {
			time.Sleep(500 * time.Millisecond) // the tunnel breaks meanwhile
			c.Write([]byte("last words"))
		}
		c.Close()
	}()
	host, ps, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(ps)
	url, relay := relayGatewayRelay(t, host, port, 0, 0)
	relay.SetResume(5 * time.Second)
	p, welcome := dialResume(t, url, "", nil)
	openEcho(t, p, host, port)
	p.send(tData, 1, "x")
	time.Sleep(100 * time.Millisecond)
	p.broken()
	time.Sleep(time.Second) // the kiosk has answered and closed

	q, back := dialResume(t, url, welcome["session"].(string), map[string]uint64{"1": 0})
	if back["resumed"] != true {
		t.Fatalf("welcome on resume: %v", back)
	}
	q.readData(1, "last words")
	for {
		kind, id, _ := q.frame()
		if kind == tAck {
			continue
		}
		if kind != tClose || id != 1 {
			t.Fatalf("frame %d for stream %d, want the close of stream 1", kind, id)
		}
		break
	}
}
