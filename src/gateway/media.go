package gateway

import (
	"encoding/binary"
	"errors"
	"math/rand"
	"net"
	"sync"
	"time"

	"ks-intercom-gateway/src/audio"
)

// ---- RTP session -------------------------------------------------------

const (
	ticksPer20ms = 160  // RTP clock ticks per packet: 8000 Hz, also for G.722
	kioskFrame   = 1280 // 80 ms at 16 kHz, samples (2560 bytes)
	maxTxQueue   = 3200 // 200 ms at 16 kHz
)

// wideband is whether the payload type carries 16 kHz audio. G.722 does, and
// the kiosks' audio passes without conversion; G.711 is 8 kHz.
func wideband(pt uint8) bool { return pt == audio.G722 }

type rtpSession struct {
	conn *net.UDPConn
	pt   uint8

	mu     sync.Mutex
	remote *net.UDPAddr
	// offered is the address from the SDP; media is taken only from its IP.
	offered *net.UDPAddr
	latch   bool
	txq     []int16 // 16 kHz, from the kiosk

	ssrc uint32
	seq  uint16
	ts   uint32

	onAudio func(frame []byte)
	quit    chan struct{}
	once    sync.Once
	wg      sync.WaitGroup
}

func newRTPSession(ip string, minPort, maxPort int) (*rtpSession, error) {
	if maxPort <= minPort {
		return nil, errors.New("rtp port range")
	}
	n := (maxPort - minPort) / 2
	start := rand.Intn(n + 1)
	for i := 0; i <= n; i++ {
		port := minPort + 2*((start+i)%(n+1))
		c, err := net.ListenUDP("udp", &net.UDPAddr{Port: port})
		if err != nil {
			continue
		}
		return &rtpSession{
			conn: c, quit: make(chan struct{}),
			ssrc: rand.Uint32(), seq: uint16(rand.Intn(1 << 16)), ts: rand.Uint32(),
		}, nil
	}
	return nil, errors.New("no free RTP port")
}

func (r *rtpSession) Port() int { return r.conn.LocalAddr().(*net.UDPAddr).Port }

// SetRemote sets where media goes, from an SDP. Media is taken only from that
// IP address; the port follows the first packet from it (symmetric RTP), so a
// PBX that sends from another port still works. A new SDP latches anew.
func (r *rtpSession) SetRemote(a *net.UDPAddr, pt uint8) {
	r.mu.Lock()
	r.remote, r.offered, r.pt, r.latch = a, a, pt, false
	r.mu.Unlock()
}

// Start runs the receive and send loops. onAudio gets 80 ms frames of
// PCM16 mono 16 kHz, the intercom's own format.
func (r *rtpSession) Start(onAudio func(frame []byte)) {
	r.onAudio = onAudio
	r.wg.Add(2)
	go r.rxLoop()
	go r.txLoop()
}

func (r *rtpSession) Close() {
	r.once.Do(func() {
		close(r.quit)
		r.conn.Close()
	})
	r.wg.Wait()
}

func (r *rtpSession) rxLoop() {
	defer r.wg.Done()
	buf := make([]byte, 2048)
	var (
		have     bool
		expected uint16
		ssrc     uint32
		up       audio.Upsampler
		dec      *audio.G722Decoder
		decPT    uint8
		pcm8     []int16
		pcm16    []int16
	)
	for {
		n, src, err := r.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		pkt := buf[:n]
		if len(pkt) < 12 || pkt[0]>>6 != 2 {
			continue
		}
		r.mu.Lock()
		pt := r.pt
		from := r.offered != nil && r.offered.IP.Equal(src.IP)
		if from && !r.latch {
			// Symmetric RTP: answer where the media really comes from.
			r.latch = true
			r.remote = src
		}
		r.mu.Unlock()
		if !from {
			continue // not from the address in the SDP
		}
		if pkt[1]&0x7F != pt {
			continue // DTMF, comfort noise...
		}
		hdr := 12 + 4*int(pkt[0]&0x0F)
		if pkt[0]&0x10 != 0 {
			if len(pkt) < hdr+4 {
				continue
			}
			hdr += 4 + 4*int(binary.BigEndian.Uint16(pkt[hdr+2:]))
		}
		end := len(pkt)
		if pkt[0]&0x20 != 0 && end > hdr {
			end -= int(pkt[end-1])
		}
		if hdr >= end {
			continue
		}
		seq := binary.BigEndian.Uint16(pkt[2:])
		pktSSRC := binary.BigEndian.Uint32(pkt[8:])
		if have && pktSSRC != ssrc {
			// Another source, e.g. after a transfer or a re-INVITE: its numbers
			// start anywhere, and the decoders start over.
			have, dec, up = false, nil, audio.Upsampler{}
		}
		if have {
			d := int16(seq - expected)
			if d < 0 && d > -100 {
				continue // late or duplicate
			}
			// Far behind means the numbering jumped, not that the packet is
			// late: it is played and counted on from, or the call stays mute.
			if d > 0 && d <= 10 {
				// Lost packets become silence, at the rate they would have had.
				for i := 0; i < int(d)*160; i++ {
					if wideband(pt) {
						pcm16 = append(pcm16, 0, 0)
					} else {
						pcm8 = append(pcm8, 0)
					}
				}
			}
		}
		have, ssrc = true, pktSSRC
		expected = seq + 1
		if wideband(pt) {
			if dec == nil || decPT != pt {
				dec, decPT = audio.NewG722Decoder(), pt
			}
			pcm16 = dec.Decode(pkt[hdr:end], pcm16)
		} else {
			pcm8 = audio.DecodeG711(pt, pkt[hdr:end], pcm8)
			pcm16 = up.Process(pcm8, pcm16)
			pcm8 = pcm8[:0]
		}
		for len(pcm16) >= kioskFrame {
			if r.onAudio != nil {
				r.onAudio(audio.PCMBytes(pcm16[:kioskFrame]))
			}
			pcm16 = pcm16[kioskFrame:]
		}
	}
}

// PushFromKiosk queues a frame of 16 kHz PCM16 for the SIP side.
func (r *rtpSession) PushFromKiosk(frame []byte) {
	s := audio.PCMSamples(frame)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.txq = append(r.txq, s...)
	if len(r.txq) > maxTxQueue {
		r.txq = r.txq[len(r.txq)-maxTxQueue:]
	}
}

func (r *rtpSession) txLoop() {
	defer r.wg.Done()
	t := time.NewTicker(20 * time.Millisecond)
	defer t.Stop()
	pkt := make([]byte, 12, 12+160) // 20 ms are 160 bytes in G.711 and G.722 alike
	var (
		down  audio.Downsampler
		pcm8  []int16
		enc   *audio.G722Encoder
		encPT uint8
	)
	for {
		select {
		case <-r.quit:
			return
		case <-t.C:
		}
		r.mu.Lock()
		remote, pt := r.remote, r.pt
		var chunk []int16
		if len(r.txq) >= 320 {
			chunk = append(chunk, r.txq[:320]...)
			r.txq = r.txq[320:]
		}
		seq, ts := r.seq, r.ts
		r.seq++
		r.ts += ticksPer20ms
		r.mu.Unlock()
		if remote == nil {
			continue
		}
		pkt = pkt[:12]
		pkt[0], pkt[1] = 0x80, pt
		binary.BigEndian.PutUint16(pkt[2:], seq)
		binary.BigEndian.PutUint32(pkt[4:], ts)
		binary.BigEndian.PutUint32(pkt[8:], r.ssrc)
		switch {
		case wideband(pt):
			// G.722 adapts to what it codes, so silence goes through the
			// encoder too.
			if enc == nil || encPT != pt {
				enc, encPT = audio.NewG722Encoder(), pt
			}
			if chunk == nil {
				chunk = make([]int16, 320)
			}
			pkt = enc.Encode(chunk, pkt)
		case chunk == nil:
			for i := 0; i < 160; i++ {
				pkt = append(pkt, audio.SilenceByte(pt))
			}
		default:
			pcm8 = down.Process(chunk, pcm8[:0])
			pkt = audio.EncodeG711(pt, pcm8, pkt)
		}
		_, _ = r.conn.WriteToUDP(pkt, remote)
	}
}
