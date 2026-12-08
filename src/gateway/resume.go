package gateway

import (
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// Resuming a call (Kiosk Satellite's docs/intercom.md, "Resuming a call"):
// an intercom that leaves the Wi-Fi during a call comes back through the
// relay, tells the other side where it is now with a resume signal and
// opens the call's audio socket again. The gateway takes it back as a kiosk
// does, on both of its sides: as the callee of a line and as the caller of a
// bridge. An intercom says it reconnects with "reconnects" when it calls a
// line, or in its answer when a bridge calls it.

// ResumeGrace is how long a call is held after its audio socket closed
// without an end, for the other side to come back. A variable for tests.
var ResumeGrace = 30 * time.Second

// resumePing is how often the audio socket of a call whose other side
// reconnects is pinged: one that answers nothing for twice as long is lost.
const resumePing = 5 * time.Second

// resumeFrom is what a resume signal says of where the other side is now.
type resumeFrom struct {
	Port int  `json:"port"`
	TLS  bool `json:"tls"`
}

// resumeGone answers a resume for a call that is over here.
func resumeGone(w http.ResponseWriter) {
	writeLineJSON(w, http.StatusNotFound, map[string]string{"status": "gone"})
}

// resumeHost is where a resume came from, the other side's new address:
// through the relay the gateway's own, whose port P leads to the intercom.
func resumeHost(req *http.Request, from resumeFrom) (string, bool) {
	host, _, _ := net.SplitHostPort(req.RemoteAddr)
	return host, host != "" && from.Port >= 1 && from.Port <= 65535
}

// callVoice carries a call's voice over its audio socket, and over the next
// one when the other side reconnects.
type callVoice struct {
	onAudio func([]byte)
	ping    time.Duration

	mu  sync.Mutex
	cur *link
}

// take starts k as the call's link; the one it replaces is let go without an
// end, as the other side has moved on to k.
func (v *callVoice) take(k *link) *link {
	k.onAudio, k.ping = v.onAudio, v.ping
	v.mu.Lock()
	old := v.cur
	v.cur = k
	v.mu.Unlock()
	k.start()
	if old != nil {
		old.drop()
	}
	return k
}

func (v *callVoice) use(conn *websocket.Conn) *link { return v.take(newLink(conn)) }

// send passes a frame to the current link, none while it is being replaced.
func (v *callVoice) send(frame []byte) {
	v.mu.Lock()
	k := v.cur
	v.mu.Unlock()
	if k != nil {
		k.send(frame)
	}
}

// close ends the current link with an end.
func (v *callVoice) close() {
	v.mu.Lock()
	k := v.cur
	v.mu.Unlock()
	if k != nil {
		k.close()
	}
}
