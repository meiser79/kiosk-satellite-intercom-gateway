package gateway

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"strconv"
	"time"

	"github.com/gorilla/websocket"
)

// Resuming a tunnel (docs/Relay.md, "Carrying a call over a change of
// network"): when the intercom's connection breaks, its streams stay, both
// ends of them open, and a new connection with the session's secret takes the
// tunnel over. Each side keeps what it sent until the other acknowledges it,
// and sends again what did not arrive.

var (
	errLost   = errors.New("the tunnel waits for the intercom")
	errRetain = errors.New("too much unacknowledged data")
)

// closedStream is a stream that ended while the tunnel waited, and why.
type closedStream struct {
	s      *stream
	reason string
}

// resumeReq is a new connection of the intercom for its tunnel.
type resumeReq struct {
	conn *websocket.Conn
	got  map[uint32]uint64 // per stream, the bytes that reached the intercom
	addr string
}

func newSession() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// SetResume sets how long a broken tunnel waits for its intercom, for tests;
// 0 is the default.
func (r *Relay) SetResume(d time.Duration) {
	r.mu.Lock()
	r.resume = d
	r.mu.Unlock()
}

func (r *Relay) resumeTime() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.resume == 0 {
		return relayResume
	}
	return r.resume
}

// resumable is the intercom's tunnel when session is its secret.
func (r *Relay) resumable(id, session string) *tunnel {
	r.mu.Lock()
	defer r.mu.Unlock()
	t := r.intercoms[id]
	if t == nil || subtle.ConstantTimeCompare([]byte(t.session), []byte(session)) != 1 {
		return nil
	}
	return t
}

// offer hands the tunnel a new connection of its intercom; false when the
// tunnel is over. A connection still open, which the gateway may not have
// found broken yet, is closed for it.
func (t *tunnel) offer(req *resumeReq) bool {
	// The connection to close is the one before this offer: once offered, the
	// tunnel may take the new one at any moment.
	cur := t.current()
	t.mu.Lock()
	if t.done {
		t.mu.Unlock()
		return false
	}
	old := t.next
	t.next = req
	t.mu.Unlock()
	if old != nil {
		old.conn.Close()
	}
	if cur != nil {
		cur.Close()
	}
	select {
	case t.wake <- struct{}{}:
	default:
	}
	return true
}

// over marks the tunnel as done; a connection offered too late is closed.
func (t *tunnel) over() {
	t.mu.Lock()
	t.done = true
	next := t.next
	t.next = nil
	t.mu.Unlock()
	if next != nil {
		next.conn.Close()
	}
	t.wmu.Lock()
	if t.conn != nil {
		t.conn.Close()
	}
	t.wmu.Unlock()
}

// takeNext is the connection offered, nil for none.
func (t *tunnel) takeNext() *resumeReq {
	t.mu.Lock()
	defer t.mu.Unlock()
	req := t.next
	t.next = nil
	return req
}

// lost is called when reading conn failed with err. It returns the connection
// to go on with, nil when the tunnel ends: one offered meanwhile, or, for a
// tunnel that broke rather than was closed, one offered within the resume
// time.
func (t *tunnel) lost(conn *websocket.Conn, err error) *websocket.Conn {
	req := t.takeNext()
	if req == nil {
		why := readError(err)
		if t.ending.Load() || !broke(err) {
			t.setReason(why)
			return nil
		}
		t.wmu.Lock()
		if t.conn == conn {
			t.conn = nil
		}
		t.wmu.Unlock()
		conn.Close()
		t.waiting.Store(true)
		wait := t.relay.resumeTime()
		log.Printf("relay: intercom %q lost its tunnel (%s), keeping its streams for %s", t.name, why, wait)
		timer := time.NewTimer(wait)
		defer timer.Stop()
		for req == nil {
			select {
			case <-t.wake:
				req = t.takeNext()
			case <-timer.C:
				t.setReason(why + ", and it did not come back")
				return nil
			case <-t.stop:
				return nil
			}
		}
	}
	conn.Close()
	t.adopt(req)
	t.waiting.Store(false)
	return req.conn
}

// broke is whether the connection broke rather than was closed on purpose or
// fell silent: only then the intercom may come back.
func broke(err error) bool {
	var ce *websocket.CloseError
	if errors.As(err, &ce) {
		return ce.Code != websocket.CloseNormalClosure
	}
	var ne interface{ Timeout() bool }
	if errors.As(err, &ne) && ne.Timeout() {
		return false
	}
	return true
}

// adopt goes on with the intercom's new connection: streams only one side
// still knows are closed, the welcome tells what arrived here, and what did
// not reach the intercom is sent again, all before anything new.
func (t *tunnel) adopt(req *resumeReq) {
	t.mu.Lock()
	streams := make(map[uint32]*stream, len(t.streams))
	for id, s := range t.streams {
		streams[id] = s
	}
	t.mu.Unlock()
	got := map[string]uint64{}
	for id, s := range streams {
		if _, ok := req.got[id]; !ok {
			t.drop(id, s, "") // the intercom no longer has it
			delete(streams, id)
			continue
		}
		got[strconv.FormatUint(uint64(id), 10)] = s.got.Load()
	}
	b, _ := json.Marshal(map[string]any{"type": "welcome", "gateway": t.relay.store.Get().GatewayID,
		"version": Version, "port": t.portNow(), "kiosks": t.relay.kiosksFor(t.id),
		"session": t.session, "resumed": true, "got": got})

	t.wmu.Lock()
	t.conn = req.conn
	// It came back over another network: it may have left home, and its
	// goodbye is no longer left out for its own records' sake (announce).
	t.home.Store(false)
	err := t.write(websocket.TextMessage, b)
	resent := 0
	for id, s := range streams {
		t.retained -= s.trim(req.got[id])
		s.ackSent.Store(s.got.Load())
		if s.opened != nil { // it reached the intercom, so its open did too
			s.openedOnce.Do(func() { close(s.opened) })
		}
		for _, k := range s.keep {
			if err == nil {
				err = t.write(websocket.BinaryMessage, dataFrame(id, k))
				resent += len(k)
			}
		}
	}
	// Streams that ended meanwhile: what the intercom did not get, then their
	// close. One it no longer knows is just forgotten.
	for id, c := range t.closing {
		n, known := req.got[id]
		if known && err == nil {
			t.retained -= c.s.trim(n)
			for _, k := range c.s.keep {
				if err == nil {
					err = t.write(websocket.BinaryMessage, dataFrame(id, k))
					resent += len(k)
				}
			}
			if err == nil {
				err = t.write(websocket.BinaryMessage, closeFrame(id, c.reason))
			}
		}
		if !known || err == nil {
			t.retained -= c.s.trim(^uint64(0))
			delete(t.closing, id)
		}
	}
	t.wmu.Unlock()
	log.Printf("relay: intercom %q came back from %s, %d streams carried over, %d bytes sent again",
		t.name, req.addr, len(streams), resent)
}

func closeFrame(id uint32, reason string) []byte {
	b := dataFrame(id, []byte(reason))
	b[0] = frameClose
	return b
}

func dataFrame(id uint32, payload []byte) []byte {
	b := make([]byte, 5+len(payload))
	b[0] = frameData
	binary.BigEndian.PutUint32(b[1:5], id)
	copy(b[5:], payload)
	return b
}

// sendData sends a stream's bytes to the intercom and keeps them until they
// are acknowledged, also while the tunnel waits for the intercom; it fails only
// with errRetain when it may keep no more.
func (t *tunnel) sendData(id uint32, s *stream, b []byte) error {
	t.wmu.Lock()
	defer t.wmu.Unlock()
	// A stream drop ended keeps nothing: drop has given back what it kept
	// (it closes done before it takes wmu), and its close went out first.
	select {
	case <-s.done:
		return nil
	default:
	}
	if t.retained+int64(len(b)) > relayRetain {
		return errRetain
	}
	k := append([]byte(nil), b...)
	s.keep = append(s.keep, k)
	t.retained += int64(len(k))
	if t.conn != nil {
		_ = t.write(websocket.BinaryMessage, dataFrame(id, k))
	}
	return nil
}

// trim forgets the kept bytes before byte n of the stream and returns how
// many; the caller holds the tunnel's wmu.
func (s *stream) trim(n uint64) int64 {
	var freed int64
	for len(s.keep) > 0 {
		k := s.keep[0]
		end := s.keepFrom + uint64(len(k))
		if end <= n {
			freed += int64(len(k))
			s.keepFrom = end
			s.keep[0] = nil
			s.keep = s.keep[1:]
			continue
		}
		if n > s.keepFrom {
			cut := n - s.keepFrom
			s.keep[0] = k[cut:]
			s.keepFrom = n
			freed += int64(cut)
		}
		break
	}
	return freed
}

// acked takes the intercom's ack for a stream.
func (t *tunnel) acked(id uint32, n uint64) {
	t.mu.Lock()
	s := t.streams[id]
	t.mu.Unlock()
	if s == nil {
		return
	}
	t.wmu.Lock()
	t.retained -= s.trim(n)
	t.wmu.Unlock()
}

// ack tells the intercom how much of a stream arrived.
func (t *tunnel) ack(id uint32, s *stream) {
	n := s.got.Load()
	var p [8]byte
	binary.BigEndian.PutUint64(p[:], n)
	if t.send(frameAck, id, p[:]) == nil {
		s.ackSent.Store(n)
	}
}

// ackLoop acknowledges once a second what came since the last ack.
func (t *tunnel) ackLoop(done chan struct{}) {
	tick := time.NewTicker(relayAckTick)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return
		case <-tick.C:
		}
		if t.waiting.Load() {
			continue
		}
		t.mu.Lock()
		var due []uint32
		for id, s := range t.streams {
			if s.got.Load() > s.ackSent.Load() {
				due = append(due, id)
			}
		}
		t.mu.Unlock()
		for _, id := range due {
			t.mu.Lock()
			s := t.streams[id]
			t.mu.Unlock()
			if s != nil {
				t.ack(id, s)
			}
		}
	}
}
