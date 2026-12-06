package gateway

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"net"
	"strings"
	"sync"
	"time"

	"ks-intercom-gateway/src/audio"
)

// Outgoing calls: the gateway calls an extension on the PBX from a bridge's
// account (the lines, lines.go). The PBX is the only peer, so every
// request goes to it, in the dialog too.

// SIPOutCall is one call the gateway placed.
type SIPOutCall struct {
	ua       *SIPUA
	acct     *sipAccount
	callID   string
	fromHdr  string // with our tag
	ruri     string
	localTag string

	mu        sync.Mutex
	toHdr     string // with the PBX's tag once it answered
	target    string // the PBX's Contact: where requests in the dialog go
	routes    []string
	cseq      int
	invite    *sipMsg // the INVITE in flight, for a CANCEL
	answered  bool
	ended     bool
	cancelled bool
	rtp       *rtpSession
	pt        uint8
	sdpSess   uint32
	sdpVer    uint32
	done      chan struct{}
	reason    string
}

// errDeclined is a final failure from the PBX; its text is status and reason.
type errDeclined struct {
	status int
	reason string
}

func (e *errDeclined) Error() string { return fmt.Sprintf("%d %s", e.status, e.reason) }

// Done is closed when the call is over.
func (c *SIPOutCall) Done() <-chan struct{} { return c.done }

// Reason says why the call ended.
func (c *SIPOutCall) Reason() string { c.mu.Lock(); defer c.mu.Unlock(); return c.reason }

// RTP is the call's media session, started by the caller of Dial.
func (c *SIPOutCall) RTP() *rtpSession { return c.rtp }

// Dial calls ext on the PBX from the account user, shown as display, and
// returns once the call is answered. Cancelling ctx before that cancels the
// call.
func (ua *SIPUA) Dial(ctx context.Context, user, ext, display string, minPort, maxPort int) (*SIPOutCall, error) {
	ua.mu.Lock()
	acct := ua.accts[user]
	ua.mu.Unlock()
	if acct == nil {
		return nil, fmt.Errorf("no SIP account %q", user)
	}
	rtp, err := newRTPSession(ua.localIP, minPort, maxPort)
	if err != nil {
		return nil, err
	}
	from := fmt.Sprintf("<sip:%s@%s>;tag=%s", user, ua.domain, randHex(4))
	if display != "" {
		from = quoteDisplay(display) + " " + from
	}
	c := &SIPOutCall{
		ua: ua, acct: acct, callID: randHex(8) + "@" + ua.localIP, fromHdr: from,
		ruri: "sip:" + ext + "@" + ua.domain, toHdr: "<sip:" + ext + "@" + ua.domain + ">",
		rtp: rtp, sdpSess: rand.Uint32() >> 1, done: make(chan struct{}),
	}
	c.localTag = hparam(from, "tag")
	c.sdpVer = c.sdpSess
	ua.mu.Lock()
	ua.outs[c.callID] = c
	ua.mu.Unlock()
	if err := c.inviteLoop(ctx); err != nil {
		c.terminate(err.Error())
		return nil, err
	}
	return c, nil
}

// quoteDisplay quotes a display name for a From header.
func quoteDisplay(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	s = strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`)
	return `"` + s + `"`
}

// offerSDP offers G.722 for 16 kHz audio like the intercoms' and G.711 for
// a PBX or phone without it.
func offerSDP(ip string, port int, sess, ver uint32) []byte {
	return []byte(fmt.Sprintf("v=0\r\no=- %d %d IN IP4 %s\r\ns=ks-intercom-gateway\r\nc=IN IP4 %s\r\nt=0 0\r\n"+
		"m=audio %d RTP/AVP %d %d %d\r\na=rtpmap:%d G722/8000\r\na=rtpmap:%d PCMA/8000\r\na=rtpmap:%d PCMU/8000\r\n"+
		"a=ptime:20\r\na=sendrecv\r\n",
		sess, ver, ip, ip, port, audio.G722, audio.PCMA, audio.PCMU, audio.G722, audio.PCMA, audio.PCMU))
}

func (c *SIPOutCall) buildInvite(authName, authVal string) *sipMsg {
	ua := c.ua
	m := &sipMsg{isReq: true, method: "INVITE", ruri: c.ruri}
	m.add("via", ua.newVia())
	m.add("max-forwards", "70")
	m.add("from", c.fromHdr)
	m.add("to", c.toHdr)
	m.add("call-id", c.callID)
	m.add("cseq", fmt.Sprintf("%d INVITE", c.cseq))
	m.add("contact", ua.contact(c.acct.cfg.User))
	m.add("allow", "INVITE, ACK, CANCEL, BYE, OPTIONS")
	m.add("user-agent", "ks-intercom-gateway/"+Version)
	if authName != "" {
		m.add(authName, authVal)
	}
	m.add("content-type", "application/sdp")
	m.body = offerSDP(ua.localIP, c.rtp.Port(), c.sdpSess, c.sdpVer)
	return m
}

// inviteLoop sends the INVITE, answers one digest challenge and waits for
// the final response.
func (c *SIPOutCall) inviteLoop(ctx context.Context) error {
	authName, authVal := "", ""
	for try := 0; try < 2; try++ {
		c.mu.Lock()
		c.cseq++
		req := c.buildInvite(authName, authVal)
		c.invite = req
		c.mu.Unlock()
		resp, err := c.inviteTransaction(ctx, req)
		if err != nil {
			return err
		}
		switch {
		case resp.status/100 == 2:
			return c.answeredBy(req, resp)
		case (resp.status == 401 || resp.status == 407) && try == 0:
			name, hn := "authorization", "www-authenticate"
			if resp.status == 407 {
				name, hn = "proxy-authorization", "proxy-authenticate"
			}
			v, err := digestAuth(resp.get(hn), "INVITE", c.ruri, c.acct.cfg.authUser(), c.acct.cfg.Password, 1)
			if err != nil {
				return err
			}
			authName, authVal = name, v
		default:
			return &errDeclined{resp.status, resp.reason}
		}
	}
	return errors.New("PBX refused the credentials")
}

// inviteTransaction is the INVITE client transaction: retransmissions until
// a provisional answer, then the wait for the final one, a CANCEL when ctx
// ends first, and the ACK of a failure.
func (c *SIPOutCall) inviteTransaction(ctx context.Context, req *sipMsg) (*sipMsg, error) {
	ua := c.ua
	branch := topBranch(req.get("via"))
	ch := make(chan *sipMsg, 16)
	ua.mu.Lock()
	ua.pending[branch] = ch
	ua.mu.Unlock()
	release := func() {
		ua.mu.Lock()
		delete(ua.pending, branch)
		ua.mu.Unlock()
	}
	data := req.bytes()
	ua.send(data, ua.pbxAddr())
	d := 500 * time.Millisecond
	retx := time.NewTimer(d)
	defer retx.Stop()
	giveUp := time.NewTimer(32 * time.Second) // Timer B, until something comes back
	defer giveUp.Stop()
	provisional, cancelled, cancelSent := false, false, false
	ctxDone := ctx.Done()
	for {
		select {
		case r := <-ch:
			if !isInviteResponse(r) {
				continue // the CANCEL's own 200, which shares the branch
			}
			if r.status < 200 {
				if !provisional {
					provisional = true
					retx.Stop()
					giveUp.Reset(3 * time.Minute) // ringing, or the PBX's own announcement
				}
				// A CANCEL waits for the first answer: before it, it could
				// overtake the INVITE.
				if cancelled && !cancelSent {
					cancelSent = true
					c.sendCancel(req)
					giveUp.Reset(32 * time.Second)
				}
				continue
			}
			if r.status >= 300 {
				c.ackFailure(req, r)
				release()
				if cancelled {
					return nil, context.Canceled
				}
				return r, nil
			}
			// 2xx: its retransmissions are acknowledged until the PBX stops.
			go c.ackRetransmits(ch, release)
			if cancelled {
				// The answer crossed the CANCEL: take the call and end it.
				c.mu.Lock()
				c.cancelled = true
				c.mu.Unlock()
			}
			return r, nil
		case <-retx.C:
			ua.send(data, ua.pbxAddr())
			if d *= 2; d > 4*time.Second {
				d = 4 * time.Second
			}
			retx.Reset(d)
		case <-giveUp.C:
			release()
			if provisional && !cancelSent {
				c.sendCancel(req)
			}
			if cancelled {
				return nil, context.Canceled
			}
			return nil, errors.New("PBX did not answer")
		case <-ctxDone:
			ctxDone = nil
			cancelled = true
			if provisional {
				cancelSent = true
				c.sendCancel(req)
			}
			giveUp.Reset(32 * time.Second)
		case <-ua.ctx.Done():
			release()
			return nil, ua.ctx.Err()
		}
	}
}

func isInviteResponse(r *sipMsg) bool {
	f := strings.Fields(r.get("cseq"))
	return len(f) == 2 && f[1] == "INVITE"
}

// ackFailure acknowledges a final failure, in the INVITE's transaction.
func (c *SIPOutCall) ackFailure(inv, resp *sipMsg) {
	m := &sipMsg{isReq: true, method: "ACK", ruri: inv.ruri}
	m.add("via", inv.get("via"))
	m.add("max-forwards", "70")
	m.add("from", inv.get("from"))
	m.add("to", resp.get("to"))
	m.add("call-id", c.callID)
	m.add("cseq", strings.Fields(inv.get("cseq"))[0]+" ACK")
	c.ua.send(m.bytes(), c.ua.pbxAddr())
}

func (c *SIPOutCall) sendCancel(inv *sipMsg) {
	m := &sipMsg{isReq: true, method: "CANCEL", ruri: inv.ruri}
	m.add("via", inv.get("via"))
	m.add("max-forwards", "70")
	m.add("from", inv.get("from"))
	m.add("to", inv.get("to"))
	m.add("call-id", c.callID)
	m.add("cseq", strings.Fields(inv.get("cseq"))[0]+" CANCEL")
	m.add("user-agent", "ks-intercom-gateway/"+Version)
	c.ua.send(m.bytes(), c.ua.pbxAddr())
}

// answeredBy takes the dialog from the 200 OK, acknowledges it and sets up
// the media.
func (c *SIPOutCall) answeredBy(inv, ok *sipMsg) error {
	ans, err := parseSDP(ok.body)
	if err != nil {
		c.mu.Lock()
		c.takeDialog(ok)
		c.mu.Unlock()
		c.sendACK()
		c.Hangup()
		return errors.New("PBX answered without audio")
	}
	pt, found := uint8(0), false
	for _, p := range ans.pts {
		if p == audio.G722 || p == audio.PCMA || p == audio.PCMU {
			pt, found = uint8(p), true
			break
		}
	}
	c.mu.Lock()
	c.takeDialog(ok)
	c.answered = true
	c.pt = pt
	cancelled := c.cancelled
	c.mu.Unlock()
	c.sendACK()
	if cancelled || !found {
		c.Hangup()
		if !found {
			return errors.New("PBX answered with a codec the gateway does not speak")
		}
		return context.Canceled
	}
	c.rtp.SetRemote(ans.addr, pt)
	return nil
}

// takeDialog reads the PBX's tag, Contact and route set; c.mu is held.
func (c *SIPOutCall) takeDialog(ok *sipMsg) {
	c.toHdr = ok.get("to")
	c.target = angleURI(ok.get("contact"))
	if c.target == "" {
		c.target = c.ruri
	}
	rr := ok.all("record-route")
	c.routes = c.routes[:0]
	for i := len(rr) - 1; i >= 0; i-- {
		c.routes = append(c.routes, rr[i])
	}
}

// inDialog builds a request in the dialog.
func (c *SIPOutCall) inDialog(method string, cseq int) *sipMsg {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := &sipMsg{isReq: true, method: method, ruri: c.target}
	m.add("via", c.ua.newVia())
	m.add("max-forwards", "70")
	for _, r := range c.routes {
		m.add("route", r)
	}
	m.add("from", c.fromHdr)
	m.add("to", c.toHdr)
	m.add("call-id", c.callID)
	m.add("cseq", fmt.Sprintf("%d %s", cseq, method))
	m.add("user-agent", "ks-intercom-gateway/"+Version)
	return m
}

func (c *SIPOutCall) sendACK() {
	c.mu.Lock()
	n := c.cseq
	c.mu.Unlock()
	c.ua.send(c.inDialog("ACK", n).bytes(), c.ua.pbxAddr())
}

// ackRetransmits acknowledges 200 OKs that come again, as the PBX resends
// it until our ACK arrives.
func (c *SIPOutCall) ackRetransmits(ch chan *sipMsg, release func()) {
	defer release()
	end := time.After(32 * time.Second)
	for {
		select {
		case r := <-ch:
			if r.status/100 == 2 && isInviteResponse(r) {
				c.sendACK()
			}
		case <-end:
			return
		case <-c.done:
			return
		}
	}
}

// Hangup ends an answered call with a BYE.
func (c *SIPOutCall) Hangup() {
	c.mu.Lock()
	if c.ended {
		c.mu.Unlock()
		return
	}
	answered := c.answered
	c.cseq++
	n := c.cseq
	c.mu.Unlock()
	if answered {
		bye := c.inDialog("BYE", n)
		ua := c.ua
		ua.wg.Add(1)
		go func() {
			defer ua.wg.Done()
			_, _ = ua.transaction(bye, 4)
		}()
	}
	c.terminate("local hangup")
}

// handleRequest takes a request from the PBX in this call's dialog.
func (c *SIPOutCall) handleRequest(req *sipMsg, src *net.UDPAddr) {
	ua := c.ua
	switch req.method {
	case "BYE":
		ua.send(ua.buildResponse(req, 200, "OK", "").bytes(), src)
		c.terminate("bye")
	case "INVITE", "UPDATE":
		// A session refresh or a move of the media: the same codec at the
		// new address.
		c.mu.Lock()
		c.sdpVer++
		pt, sess, ver := c.pt, c.sdpSess, c.sdpVer
		c.mu.Unlock()
		if o, err := parseSDP(req.body); err == nil {
			c.rtp.SetRemote(o.addr, pt)
		}
		r := ua.buildResponse(req, 200, "OK", "")
		r.add("contact", ua.contact(c.acct.cfg.User))
		r.add("allow", "INVITE, ACK, CANCEL, BYE, OPTIONS")
		r.add("content-type", "application/sdp")
		r.body = buildSDP(ua.localIP, c.rtp.Port(), pt, sess, ver)
		ua.send(r.bytes(), src)
	case "ACK":
	default:
		ua.send(ua.buildResponse(req, 200, "OK", "").bytes(), src)
	}
}

func (c *SIPOutCall) terminate(reason string) {
	c.mu.Lock()
	if c.ended {
		c.mu.Unlock()
		return
	}
	c.ended = true
	c.reason = reason
	c.mu.Unlock()
	close(c.done)
	c.rtp.Close()
	c.ua.mu.Lock()
	delete(c.ua.outs, c.callID)
	c.ua.mu.Unlock()
	log.Printf("sip: outgoing call %s ended (%s)", c.callID, reason)
}

// declinedStatus is the SIP status of a refused call, 0 for any other error.
func declinedStatus(err error) int {
	var d *errDeclined
	if errors.As(err, &d) {
		return d.status
	}
	return 0
}
