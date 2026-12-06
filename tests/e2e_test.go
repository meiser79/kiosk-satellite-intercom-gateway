package tests

import (
	"encoding/binary"
	"fmt"
	"math"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"ks-intercom-gateway/src/audio"
	"ks-intercom-gateway/src/gateway"
)

const testKey = "test-intercom-key"

// setup starts a gateway against the fake PBX and the given kiosks and waits
// until its account is registered.
func setup(t *testing.T, key string, kiosks ...*fakeKiosk) (*gateway.Manager, *fakePBX) {
	t.Helper()
	var ks []gateway.Kiosk
	for _, k := range kiosks {
		ks = append(ks, gateway.Kiosk{Name: k.mode, Host: "127.0.0.1", Port: k.port()})
	}
	return setupWith(t, key, ks, nil)
}

// setupWith is setup for kiosks configured by hand, with an mDNS browser
// when disc is set.
func setupWith(t *testing.T, key string, ks []gateway.Kiosk, disc *gateway.Discovery) (*gateway.Manager, *fakePBX) {
	t.Helper()
	pbx := newFakePBX(t)
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	sigPort := ln.Addr().(*net.TCPAddr).Port
	store, err := gateway.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr := gateway.NewManager(store, sigPort, sigPort+1)
	if disc != nil {
		mgr.SetDiscovery(disc)
	}
	go http.Serve(ln, mgr.SignalHandler())
	t.Cleanup(func() { ln.Close(); mgr.Close() })

	cfg, err := store.Update(gateway.Config{
		IntercomKey: key,
		SIP: gateway.SIPConfig{Server: fmt.Sprintf("127.0.0.1:%d", pbx.port()), LocalIP: "127.0.0.1",
			LocalPort: freeUDP(t), RTPMin: 21000, RTPMax: 21100, RingTimeout: 10},
		Bridges: []gateway.Bridge{{ID: "b1", Name: "Test", Enabled: true, User: pbxUser, Password: pbxPass, Mode: "ring", Kiosks: ks}},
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
		t.Fatalf("gateway did not register (digest rejected: %v)", pbx.authBad.Load())
	}
	return mgr, pbx
}

func TestCallThroughMultipleKiosks(t *testing.T) {
	decl := newFakeKiosk(t, testKey, "decline")
	ans := newFakeKiosk(t, testKey, "answer")
	mgr, pbx := setup(t, testKey, decl, ans)
	pbx.fromHdr = `"Anna Muster" <sip:0301234@pbx>;tag=pbxtag`

	pbx.invite("call-1@pbx")
	pbx.wait(180, 5*time.Second)
	ok := pbx.wait(200, 8*time.Second)
	toTag := param(ok.get("to"), "tag")
	pbx.send("ACK", "call-1@pbx", 1, toTag, nil)

	// Both kiosks were rung and both show the SIP caller; the answerer won.
	for _, k := range []*fakeKiosk{decl, ans} {
		select {
		case n := <-k.names:
			if n != "Anna Muster (0301234)" {
				t.Fatalf("kiosk %s shows caller %q", k.mode, n)
			}
		case <-time.After(time.Second):
			t.Fatalf("kiosk %s was not rung", k.mode)
		}
	}

	// SIP -> kiosk: 1.2 s of a 300 Hz tone in 20 ms PCMU packets.
	heard := make(chan bool, 1)
	go func() { // kiosk -> SIP: the gateway must send the kiosk's 440 Hz tone as RTP
		buf := make([]byte, 2048)
		pbx.rtp.SetReadDeadline(time.Now().Add(5 * time.Second))
		peak := 0
		for peak <= 2000 {
			n, _, err := pbx.rtp.ReadFromUDP(buf)
			if err != nil {
				break
			}
			for _, b := range buf[12:n] {
				if v := int(math.Abs(float64(audio.UlawDecode(b)))); v > peak {
					peak = v
				}
			}
		}
		heard <- peak > 2000
	}()
	checkOrigin(t, ok)
	gw := mediaAddr(ok)
	seq, ts := uint16(100), uint32(0)
	for i := 0; i < 60; i++ {
		pkt := make([]byte, 12, 172)
		pkt[0], pkt[1] = 0x80, 0
		binary.BigEndian.PutUint16(pkt[2:], seq)
		binary.BigEndian.PutUint32(pkt[4:], ts)
		binary.BigEndian.PutUint32(pkt[8:], 0xABCDEF)
		for j := 0; j < 160; j++ {
			pkt = append(pkt, audio.UlawEncode(int16(6000*math.Sin(2*math.Pi*300*float64(int(ts)+j)/8000))))
		}
		pbx.rtp.WriteToUDP(pkt, gw)
		seq++
		ts += 160
		time.Sleep(20 * time.Millisecond)
	}

	select {
	case f := <-ans.frames:
		if len(f) != 2*kioskFrame {
			t.Fatalf("frame is %d bytes, want %d", len(f), 2*kioskFrame)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the kiosk got no audio from the SIP side")
	}
	var peak int16
	for len(ans.frames) > 0 {
		for _, v := range samples(<-ans.frames) {
			if v > peak {
				peak = v
			}
		}
	}
	if peak < 3000 {
		t.Fatalf("tone too quiet at the kiosk: %d", peak)
	}
	if !<-heard {
		t.Fatal("the SIP side never heard the kiosk's tone")
	}

	st := mgr.Status()
	if len(st.Calls) != 1 || st.Calls[0].State != "in_call" {
		t.Fatalf("status: %+v", st)
	}
	if len(st.Accounts) != 1 || st.Accounts[0].State != "registered" {
		t.Fatalf("accounts: %+v", st.Accounts)
	}

	pbx.send("BYE", "call-1@pbx", 2, toTag, nil)
	pbx.wait(200, 3*time.Second)
	select {
	case <-ans.ended:
	case <-time.After(3 * time.Second):
		t.Fatal("the kiosk was not told to end the call")
	}
	select {
	case a := <-ans.signals:
		if a != "hangup" {
			t.Fatalf("signal %q", a)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no hangup signal to the kiosk")
	}
}

func TestAllDecline(t *testing.T) {
	_, pbx := setup(t, testKey, newFakeKiosk(t, testKey, "decline"))
	pbx.invite("call-2@pbx")
	pbx.wait(603, 6*time.Second)
}

func TestDoNotDisturbGivesBusy(t *testing.T) {
	_, pbx := setup(t, testKey, newFakeKiosk(t, testKey, "dnd"))
	pbx.invite("call-3@pbx")
	pbx.wait(486, 6*time.Second)
}

func TestWrongKeyIsRefused(t *testing.T) {
	_, pbx := setup(t, testKey, newFakeKiosk(t, "another-key", "answer"))
	pbx.invite("call-4@pbx")
	pbx.wait(503, 6*time.Second)
}

func TestCallerCancels(t *testing.T) {
	// Rings, then declines after 150 ms; the CANCEL comes first.
	_, pbx := setup(t, testKey, newFakeKiosk(t, testKey, "decline"))
	pbx.invite("call-5@pbx")
	pbx.wait(180, 5*time.Second)
	pbx.send("CANCEL", "call-5@pbx", 1, "", nil)
	pbx.wait(487, 3*time.Second)
}

func TestPBXKeepAliveIsAnswered(t *testing.T) {
	_, pbx := setup(t, testKey, newFakeKiosk(t, testKey, "answer"))
	pbx.send("OPTIONS", "opt-1@pbx", 1, "", nil)
	pbx.wait(200, 2*time.Second)
}

// A restarting PBX forgets the registration. The gateway notices the outage
// through its keep-alive and registers again as soon as the PBX is back,
// without waiting for its next refresh.
func TestReRegistersAfterPBXRestart(t *testing.T) {
	old := gateway.SIPKeepAlive
	gateway.SIPKeepAlive = 200 * time.Millisecond
	t.Cleanup(func() { gateway.SIPKeepAlive = old })
	mgr, pbx := setup(t, testKey, newFakeKiosk(t, testKey, "answer"))

	pbx.down.Store(true)
	deadline := time.Now().Add(8 * time.Second)
	for mgr.Status().Accounts[0].State != "error" {
		if time.Now().After(deadline) {
			t.Fatalf("outage not noticed: %+v", mgr.Status().Accounts)
		}
		time.Sleep(50 * time.Millisecond)
	}
	pbx.down.Store(false)
	select {
	case <-pbx.regd:
	case <-time.After(3 * time.Second):
		t.Fatal("gateway did not register again after the PBX came back")
	}
	if pbx.pings.Load() == 0 {
		t.Fatal("no keep-alive reached the PBX")
	}
}

// The keep-alive answers the PBX's challenge and reuses the nonce, so only
// the first ping is refused with 401 while the nonce stays valid.
func TestKeepAliveAuthenticates(t *testing.T) {
	old := gateway.SIPKeepAlive
	gateway.SIPKeepAlive = 100 * time.Millisecond
	t.Cleanup(func() { gateway.SIPKeepAlive = old })
	_, pbx := setup(t, testKey, newFakeKiosk(t, testKey, "answer"))

	deadline := time.Now().Add(5 * time.Second)
	for pbx.pings.Load() < 5 {
		if time.Now().After(deadline) {
			t.Fatalf("authenticated pings: %d, challenged: %d", pbx.pings.Load(), pbx.optChal.Load())
		}
		time.Sleep(50 * time.Millisecond)
	}
	if n := pbx.optChal.Load(); n != 1 {
		t.Fatalf("pings challenged %d times, want once", n)
	}
}

// A kiosk added from the mDNS list is called where it announces itself now,
// not at the address it had when it was added.
func TestCallFollowsKioskToNewAddress(t *testing.T) {
	k := newFakeKiosk(t, testKey, "answer")
	disc := gateway.NewDiscovery()
	disc.HandlePacket(announcement("kiosk-42", "Hallway", "127.0.0.1", k.port(), 120), &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	_, pbx := setupWith(t, testKey, []gateway.Kiosk{{ID: "kiosk-42", Name: "Hallway", Host: "192.0.2.1", Port: 2324}}, disc)

	pbx.invite("call-mdns@pbx")
	pbx.wait(180, 5*time.Second)
	pbx.send("CANCEL", "call-mdns@pbx", 1, "", nil)
	pbx.wait(487, 3*time.Second)
}

// level is a tone's amplitude in samples at the given rate (Goertzel).
func level(s []int16, f, rate float64) float64 {
	w := 2 * math.Pi * f / rate
	var s1, s2 float64
	for _, v := range s {
		s1, s2 = float64(v)+2*math.Cos(w)*s1-s2, s1
	}
	return 2 * math.Sqrt(s1*s1+s2*s2-2*math.Cos(w)*s1*s2) / float64(len(s))
}

// answered sets up a call with one answering kiosk and returns it, the PBX,
// the gateway's 200 OK and the To tag.
func answered(t *testing.T, media string) (*fakeKiosk, *fakePBX, *msg, string) {
	t.Helper()
	k := newFakeKiosk(t, testKey, "answer")
	_, pbx := setup(t, testKey, k)
	pbx.media = media
	pbx.invite("call-w@pbx")
	ok := pbx.wait(200, 8*time.Second)
	toTag := param(ok.get("to"), "tag")
	pbx.send("ACK", "call-w@pbx", 1, toTag, nil)
	return k, pbx, ok, toTag
}

// rtpPacket is a packet of payload type pt.
func rtpPacket(pt uint8, seq uint16, ts uint32, payload []byte) []byte {
	pkt := make([]byte, 12, 12+len(payload))
	pkt[0], pkt[1] = 0x80, pt
	binary.BigEndian.PutUint16(pkt[2:], seq)
	binary.BigEndian.PutUint32(pkt[4:], ts)
	binary.BigEndian.PutUint32(pkt[8:], 0xABCDEF)
	return append(pkt, payload...)
}

// Offered G.722, the gateway takes it before G.711, and a 6 kHz tone, which
// G.711 at 8 kHz cannot carry, reaches the kiosk; the kiosk's tone comes back
// as G.722, 160 bytes and 160 timestamp ticks per 20 ms.
func TestWidebandCallWithG722(t *testing.T) {
	k, pbx, ok, toTag := answered(t,
		"0 9 101\r\na=rtpmap:0 PCMU/8000\r\na=rtpmap:9 G722/8000\r\na=rtpmap:101 telephone-event/8000")
	if !strings.Contains(string(ok.body), "m=audio ") || !strings.Contains(string(ok.body), " RTP/AVP 9\r\n") ||
		!strings.Contains(string(ok.body), "a=rtpmap:9 G722/8000") {
		t.Fatalf("answer does not take G.722:\n%s", ok.body)
	}

	heard := make(chan float64, 1)
	go func() {
		buf := make([]byte, 2048)
		pbx.rtp.SetReadDeadline(time.Now().Add(5 * time.Second))
		dec := audio.NewG722Decoder()
		var pcm []int16
		var lastTS uint32
		for len(pcm) < 16000 {
			n, _, err := pbx.rtp.ReadFromUDP(buf)
			if err != nil {
				break
			}
			ts := binary.BigEndian.Uint32(buf[4:])
			if buf[1]&0x7F != 9 || n != 12+160 || (lastTS != 0 && ts-lastTS != 160) {
				t.Errorf("packet: type %d, %d bytes, timestamp +%d", buf[1]&0x7F, n, ts-lastTS)
				break
			}
			lastTS = ts
			pcm = dec.Decode(buf[12:n], pcm)
		}
		heard <- level(pcm, 440, 16000)
	}()

	gw := mediaAddr(ok)
	enc := audio.NewG722Encoder()
	for i := 0; i < 60; i++ {
		s := make([]int16, 320)
		for j := range s {
			s[j] = int16(6000 * math.Sin(2*math.Pi*6000*float64(i*320+j)/16000))
		}
		pbx.rtp.WriteToUDP(rtpPacket(9, uint16(100+i), uint32(160*i), enc.Encode(s, nil)), gw)
		time.Sleep(20 * time.Millisecond)
	}
	var got []int16
	for len(k.frames) > 0 {
		got = append(got, samples(<-k.frames)...)
	}
	if len(got) < 8000 {
		t.Fatalf("the kiosk got %d samples", len(got))
	}
	if l := level(got[1600:], 6000, 16000); l < 3000 {
		t.Fatalf("a 6 kHz tone reached the kiosk at %.0f of 6000", l)
	}
	if l := <-heard; l < 4000 {
		t.Fatalf("the kiosk's 440 Hz tone reached the PBX at %.0f of 8000", l)
	}
	pbx.send("BYE", "call-w@pbx", 2, toTag, nil)
	pbx.wait(200, 3*time.Second)
}

// Media is taken only from the address in the SDP: packets from elsewhere are
// not played, and the gateway does not start sending there.
func TestRTPOnlyFromTheOfferedAddress(t *testing.T) {
	k, pbx, ok, toTag := answered(t, "0\r\na=rtpmap:0 PCMU/8000")
	other, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.2")})
	if err != nil {
		t.Skip("no 127.0.0.2 here:", err)
	}
	defer other.Close()
	gw := mediaAddr(ok)
	loud := make([]byte, 160)
	for i := range loud {
		loud[i] = audio.UlawEncode(int16(8000 * math.Sin(2*math.Pi*400*float64(i)/8000)))
	}
	for i := 0; i < 30; i++ {
		other.WriteToUDP(rtpPacket(0, uint16(i), uint32(160*i), loud), gw)
		time.Sleep(20 * time.Millisecond)
	}
	var peak int16
	for len(k.frames) > 0 {
		for _, v := range samples(<-k.frames) {
			if v > peak {
				peak = v
			}
		}
	}
	if peak > 100 {
		t.Fatalf("a stranger's RTP reached the kiosk: peak %d", peak)
	}
	other.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if _, _, err := other.ReadFromUDP(make([]byte, 2048)); err == nil {
		t.Fatal("the gateway sends its audio to the stranger")
	}
	pbx.send("BYE", "call-w@pbx", 2, toTag, nil)
	pbx.wait(200, 3*time.Second)
}

// The caller hears it ring as soon as one kiosk rings, not only once the
// slowest kiosk has answered.
func TestRingingDoesNotWaitForTheSlowestKiosk(t *testing.T) {
	_, pbx := setup(t, testKey, newFakeKiosk(t, testKey, "ring"), newFakeKiosk(t, testKey, "slow"))
	start := time.Now()
	pbx.invite("call-r@pbx")
	pbx.wait(180, 5*time.Second)
	if d := time.Since(start); d > time.Second {
		t.Fatalf("180 Ringing came after %v", d)
	}
	pbx.send("CANCEL", "call-r@pbx", 1, "", nil)
}

// A kiosk's hangup signal ends the call even when its audio socket stays
// open, as a link over mobile data may hang.
func TestHangupSignalEndsTheCall(t *testing.T) {
	k := newFakeKiosk(t, testKey, "hangup")
	_, pbx := setup(t, testKey, k)
	pbx.invite("call-h@pbx")
	ok := pbx.wait(200, 8*time.Second)
	pbx.send("ACK", "call-h@pbx", 1, param(ok.get("to"), "tag"), nil)
	bye := pbx.request("BYE", 5*time.Second)
	pbx.conn.WriteToUDP(reply(bye, 200, "OK", param(ok.get("to"), "tag")), pbx.gw)
}

// A new SSRC whose numbers start far below the old ones, as after a transfer,
// is played: the kiosk hears the tone that follows.
func TestAudioFollowsANewSource(t *testing.T) {
	k, pbx, ok, toTag := answered(t, "0\r\na=rtpmap:0 PCMU/8000")
	gw := mediaAddr(ok)
	quiet, loud := make([]byte, 160), make([]byte, 160)
	for i := range loud {
		quiet[i] = audio.UlawEncode(0)
		loud[i] = audio.UlawEncode(int16(8000 * math.Sin(2*math.Pi*400*float64(i)/8000)))
	}
	for i := 0; i < 20; i++ {
		pkt := rtpPacket(0, uint16(30000+i), uint32(160*i), quiet)
		pbx.rtp.WriteToUDP(pkt, gw)
		time.Sleep(20 * time.Millisecond)
	}
	for i := 0; i < 40; i++ {
		pkt := rtpPacket(0, uint16(100+i), uint32(160*i), loud)
		binary.BigEndian.PutUint32(pkt[8:], 0x1234)
		pbx.rtp.WriteToUDP(pkt, gw)
		time.Sleep(20 * time.Millisecond)
	}
	var peak int16
	for len(k.frames) > 0 {
		for _, v := range samples(<-k.frames) {
			if v > peak {
				peak = v
			}
		}
	}
	if peak < 3000 {
		t.Fatalf("the new source is not heard: peak %d", peak)
	}
	pbx.send("BYE", "call-w@pbx", 2, toTag, nil)
	pbx.wait(200, 3*time.Second)
}

// The status page asks for the status all along a call, while the kiosks are
// rung and answer: run with -race, this must not race with the call.
func TestStatusDuringACall(t *testing.T) {
	mgr, pbx := setup(t, testKey, newFakeKiosk(t, testKey, "decline"), newFakeKiosk(t, testKey, "answer"))
	stop := make(chan struct{})
	polled := make(chan int)
	go func() {
		n := 0
		for {
			select {
			case <-stop:
				polled <- n
				return
			default:
			}
			for _, c := range mgr.Status().Calls {
				n += len(c.Kiosks)
			}
		}
	}()
	pbx.invite("call-s@pbx")
	ok := pbx.wait(200, 8*time.Second)
	pbx.send("ACK", "call-s@pbx", 1, param(ok.get("to"), "tag"), nil)
	time.Sleep(200 * time.Millisecond)
	close(stop)
	if n := <-polled; n == 0 {
		t.Fatal("the status never showed the call's kiosks")
	}
	pbx.send("BYE", "call-s@pbx", 2, param(ok.get("to"), "tag"), nil)
}
