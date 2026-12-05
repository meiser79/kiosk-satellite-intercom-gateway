package gateway

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"ks-intercom-gateway/src/audio"
)

type hdr struct{ name, value string }

type sipMsg struct {
	isReq  bool
	method string
	ruri   string
	status int
	reason string
	h      []hdr
	body   []byte
}

var compact = map[string]string{
	"i": "call-id", "v": "via", "f": "from", "t": "to", "m": "contact",
	"l": "content-length", "c": "content-type",
}

func parseSIP(b []byte) (*sipMsg, error) {
	head, body := b, []byte(nil)
	if i := bytes.Index(b, []byte("\r\n\r\n")); i >= 0 {
		head, body = b[:i], b[i+4:]
	}
	lines := strings.Split(string(head), "\r\n")
	if len(lines) == 0 || lines[0] == "" {
		return nil, errors.New("empty message")
	}
	m := &sipMsg{}
	first := strings.Fields(lines[0])
	switch {
	case len(first) >= 3 && first[0] == "SIP/2.0":
		code, err := strconv.Atoi(first[1])
		if err != nil {
			return nil, errors.New("bad status")
		}
		m.status = code
		m.reason = strings.Join(first[2:], " ")
	case len(first) == 3 && first[2] == "SIP/2.0":
		m.isReq, m.method, m.ruri = true, first[0], first[1]
	default:
		return nil, errors.New("bad start line")
	}
	for _, l := range lines[1:] {
		if l == "" {
			continue
		}
		if (l[0] == ' ' || l[0] == '\t') && len(m.h) > 0 {
			m.h[len(m.h)-1].value += " " + strings.TrimSpace(l)
			continue
		}
		i := strings.IndexByte(l, ':')
		if i < 0 {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(l[:i]))
		if full, ok := compact[name]; ok {
			name = full
		}
		m.h = append(m.h, hdr{name, strings.TrimSpace(l[i+1:])})
	}
	if cl := m.get("content-length"); cl != "" {
		if n, err := strconv.Atoi(cl); err == nil && n >= 0 && n < len(body) {
			body = body[:n]
		}
	}
	m.body = body
	return m, nil
}

func (m *sipMsg) get(name string) string {
	for _, h := range m.h {
		if h.name == name {
			return h.value
		}
	}
	return ""
}

func (m *sipMsg) all(name string) []string {
	var out []string
	for _, h := range m.h {
		if h.name == name {
			out = append(out, h.value)
		}
	}
	return out
}

func (m *sipMsg) add(name, value string) { m.h = append(m.h, hdr{strings.ToLower(name), value}) }

func canon(n string) string {
	switch n {
	case "call-id":
		return "Call-ID"
	case "cseq":
		return "CSeq"
	case "www-authenticate":
		return "WWW-Authenticate"
	}
	parts := strings.Split(n, "-")
	for i, p := range parts {
		if p != "" {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return strings.Join(parts, "-")
}

func (m *sipMsg) bytes() []byte {
	var b bytes.Buffer
	if m.isReq {
		fmt.Fprintf(&b, "%s %s SIP/2.0\r\n", m.method, m.ruri)
	} else {
		fmt.Fprintf(&b, "SIP/2.0 %d %s\r\n", m.status, m.reason)
	}
	for _, h := range m.h {
		if h.name == "content-length" {
			continue
		}
		fmt.Fprintf(&b, "%s: %s\r\n", canon(h.name), h.value)
	}
	fmt.Fprintf(&b, "Content-Length: %d\r\n\r\n", len(m.body))
	b.Write(m.body)
	return b.Bytes()
}

// ---- header helpers -------------------------------------------------------

// angleURI returns the URI of a From/To/Contact value.
func angleURI(v string) string {
	if i := strings.IndexByte(v, '<'); i >= 0 {
		if j := strings.IndexByte(v[i:], '>'); j > 0 {
			return v[i+1 : i+j]
		}
	}
	if i := strings.IndexAny(v, ";,"); i >= 0 {
		v = v[:i]
	}
	return strings.TrimSpace(v)
}

func uriUser(uri string) string {
	uri = strings.TrimPrefix(strings.TrimPrefix(uri, "sips:"), "sip:")
	if i := strings.IndexByte(uri, '@'); i >= 0 {
		return uri[:i]
	}
	return ""
}

// uriNumber is who a URI names: the user of a sip: URI, the number of a tel:
// URI (RFC 3966) without its parameters and visual separators.
func uriNumber(uri string) string {
	var n string
	if t, ok := strings.CutPrefix(strings.ToLower(uri), "tel:"); ok {
		n = uri[len(uri)-len(t):]
		if i := strings.IndexByte(n, ';'); i >= 0 {
			n = n[:i]
		}
		n = strings.Map(func(r rune) rune {
			if strings.ContainsRune("-.()", r) {
				return -1
			}
			return r
		}, n)
	} else {
		n = uriUser(uri)
		if i := strings.IndexByte(n, ';'); i >= 0 {
			n = n[:i]
		}
	}
	if u, err := url.PathUnescape(n); err == nil {
		n = u
	}
	return n
}

// headerValues splits a header's comma-separated values, not at commas in a
// quoted display name or inside <>.
func headerValues(h string) []string {
	var out []string
	quoted, angle, start := false, false, 0
	for i := 0; i < len(h); i++ {
		switch c := h[i]; {
		case c == '\\' && quoted:
			i++
		case c == '"':
			quoted = !quoted
		case c == '<' && !quoted:
			angle = true
		case c == '>' && !quoted:
			angle = false
		case c == ',' && !quoted && !angle:
			if v := strings.TrimSpace(h[start:i]); v != "" {
				out = append(out, v)
			}
			start = i + 1
		}
	}
	if v := strings.TrimSpace(h[start:]); v != "" {
		out = append(out, v)
	}
	return out
}

func uriHostPort(uri string) string {
	uri = strings.TrimPrefix(strings.TrimPrefix(uri, "sips:"), "sip:")
	if i := strings.IndexByte(uri, '@'); i >= 0 {
		uri = uri[i+1:]
	}
	if i := strings.IndexAny(uri, ";?"); i >= 0 {
		uri = uri[:i]
	}
	return uri
}

// hparam reads ;name=value from a header value, outside the angle brackets.
func hparam(v, name string) string {
	if i := strings.LastIndexByte(v, '>'); i >= 0 {
		v = v[i:]
	}
	for _, p := range strings.Split(v, ";")[1:] {
		kv := strings.SplitN(strings.TrimSpace(p), "=", 2)
		if strings.EqualFold(kv[0], name) && len(kv) == 2 {
			return strings.Trim(strings.TrimSpace(kv[1]), "\"")
		}
	}
	return ""
}

func newBranch() string { return "z9hG4bK" + randHex(6) }

func topBranch(via string) string {
	for _, p := range strings.Split(via, ";") {
		p = strings.TrimSpace(p)
		if strings.HasPrefix(strings.ToLower(p), "branch=") {
			return p[7:]
		}
	}
	return ""
}

// ---- digest authentication (MD5, RFC 2617) -----------------------------------

var digestParam = regexp.MustCompile(`(\w+)=("([^"]*)"|[^,\s]+)`)

func md5hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

// digestAuth answers a challenge. nc counts the requests sent with this
// nonce, starting at 1: a server may take a repeated count for a replay.
func digestAuth(challenge, method, uri, user, pass string, nc int) (string, error) {
	if !strings.HasPrefix(strings.ToLower(challenge), "digest") {
		return "", errors.New("unsupported auth scheme")
	}
	p := map[string]string{}
	for _, m := range digestParam.FindAllStringSubmatch(challenge[6:], -1) {
		v := m[2]
		if strings.HasPrefix(v, "\"") {
			v = m[3]
		}
		p[strings.ToLower(m[1])] = v
	}
	if alg := p["algorithm"]; alg != "" && !strings.EqualFold(alg, "MD5") {
		return "", fmt.Errorf("unsupported digest algorithm %s", alg)
	}
	realm, nonce := p["realm"], p["nonce"]
	ha1 := md5hex(user + ":" + realm + ":" + pass)
	ha2 := md5hex(method + ":" + uri)
	var resp, extra string
	if qop := p["qop"]; strings.Contains(qop, "auth") {
		cnonce, ncs := randHex(8), fmt.Sprintf("%08x", nc)
		resp = md5hex(ha1 + ":" + nonce + ":" + ncs + ":" + cnonce + ":auth:" + ha2)
		extra = fmt.Sprintf(`, qop=auth, nc=%s, cnonce="%s"`, ncs, cnonce)
	} else {
		resp = md5hex(ha1 + ":" + nonce + ":" + ha2)
	}
	out := fmt.Sprintf(`Digest username="%s", realm="%s", nonce="%s", uri="%s", response="%s", algorithm=MD5%s`,
		user, realm, nonce, uri, resp, extra)
	if op := p["opaque"]; op != "" {
		out += fmt.Sprintf(`, opaque="%s"`, op)
	}
	return out, nil
}

// ---- SDP -----------------------------------------------------------------

type sdpOffer struct {
	addr *net.UDPAddr
	pts  []int
}

func parseSDP(body []byte) (*sdpOffer, error) {
	var sessIP, mediaIP string
	port := 0
	var pts []int
	inAudio := false
	for _, l := range strings.Split(string(body), "\n") {
		l = strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(l, "c=IN IP4 "):
			ip := strings.Fields(l[9:])[0]
			if inAudio {
				mediaIP = ip
			} else {
				sessIP = ip
			}
		case strings.HasPrefix(l, "m="):
			inAudio = false
			f := strings.Fields(l[2:])
			if len(f) >= 4 && f[0] == "audio" && port == 0 {
				p, err := strconv.Atoi(f[1])
				if err != nil {
					continue
				}
				port, inAudio = p, true
				for _, s := range f[3:] {
					if n, err := strconv.Atoi(s); err == nil {
						pts = append(pts, n)
					}
				}
			}
		}
	}
	ip := mediaIP
	if ip == "" {
		ip = sessIP
	}
	if port == 0 || ip == "" {
		return nil, errors.New("no audio media in SDP")
	}
	a := net.ParseIP(ip)
	if a == nil {
		return nil, errors.New("bad SDP address")
	}
	return &sdpOffer{addr: &net.UDPAddr{IP: a, Port: port}, pts: pts}, nil
}

// pickCodec takes G.722 when it is offered, for 16 kHz audio like the kiosks'
// without conversion; otherwise the first G.711 the offer lists.
func (o *sdpOffer) pickCodec() (uint8, bool) {
	for _, p := range o.pts {
		if p == audio.G722 {
			return audio.G722, true
		}
	}
	for _, p := range o.pts {
		if p == audio.PCMU || p == audio.PCMA {
			return uint8(p), true
		}
	}
	return 0, false
}

// buildSDP answers with one audio stream. sess and ver go into the origin
// line, which RFC 4566 wants decimal: Asterisk rejects "Invalid SDP origin
// line" when they start with a letter.
func buildSDP(ip string, port int, pt uint8, sess, ver uint32) []byte {
	// G.722 names a clock of 8000 Hz although it samples at 16 kHz (RFC 3551).
	name := "PCMU"
	switch pt {
	case audio.PCMA:
		name = "PCMA"
	case audio.G722:
		name = "G722"
	}
	return []byte(fmt.Sprintf("v=0\r\no=- %d %d IN IP4 %s\r\ns=ks-intercom-gateway\r\nc=IN IP4 %s\r\nt=0 0\r\nm=audio %d RTP/AVP %d\r\na=rtpmap:%d %s/8000\r\na=ptime:20\r\na=sendrecv\r\n",
		sess, ver, ip, ip, port, pt, pt, name))
}

// displayName returns the quoted or bare display name of a From/PAI value.
func displayName(v string) string {
	i := strings.IndexByte(v, '<')
	if i <= 0 {
		return ""
	}
	n := strings.TrimSpace(v[:i])
	if len(n) >= 2 && n[0] == '"' && strings.HasSuffix(n, `"`) {
		n = strings.ReplaceAll(n[1:len(n)-1], `\"`, `"`)
	}
	return strings.TrimSpace(n)
}

// callerLabel is what the kiosk shows for a SIP caller: "Name (number)",
// or just the number or the name. P-Asserted-Identity wins over From, as a
// PBX puts the verified caller id there on trunk calls.
func CallerLabel(from, pai string) string {
	// P-Asserted-Identity may hold a sip: and a tel: URI; the first that names
	// someone wins, else From.
	name, num := "", ""
	for _, v := range append(headerValues(pai), from) {
		if name, num = displayName(v), uriNumber(angleURI(v)); name != "" || num != "" {
			break
		}
	}
	var out string
	switch {
	case name != "" && num != "" && name != num:
		out = name + " (" + num + ")"
	case name != "":
		out = name
	default:
		out = num
	}
	clean := make([]rune, 0, len(out))
	for _, r := range out {
		if r >= 0x20 && r != 0x7f {
			clean = append(clean, r)
		}
	}
	if len(clean) > 40 {
		clean = append(clean[:39], '…')
	}
	return strings.TrimSpace(string(clean))
}
