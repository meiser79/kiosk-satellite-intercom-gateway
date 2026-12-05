package audio

// ---- G.722 -------------------------------------------------------------
//
// ITU-T G.722 at 64 kbit/s: 16 kHz PCM split by a QMF into a low and a high
// band, each coded with sub-band ADPCM (6 and 2 bits per pair of samples).
// One byte carries two input samples; the high band's two bits are on top.
// The blocks follow the ITU reference algorithm; the names in the comments
// are the ITU's.
//
// RTP carries it as static payload type 9 with a clock of 8000 Hz although it
// samples at 16 kHz (RFC 3551, 4.5.2): 20 ms are 320 samples, 160 bytes and
// 160 timestamp ticks.

// G722 is the static RTP payload type of G.722.
const G722 = 9

var (
	g722q6 = [32]int{0, 35, 72, 110, 150, 190, 233, 276, 323, 370, 422, 473, 530, 587, 650, 714,
		786, 858, 940, 1023, 1121, 1219, 1339, 1458, 1612, 1765, 1980, 2195, 2557, 2919, 0, 0}
	g722iln = [32]int{0, 63, 62, 31, 30, 29, 28, 27, 26, 25, 24, 23, 22, 21, 20, 19,
		18, 17, 16, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 0}
	g722ilp = [32]int{0, 61, 60, 59, 58, 57, 56, 55, 54, 53, 52, 51, 50, 49, 48, 47,
		46, 45, 44, 43, 42, 41, 40, 39, 38, 37, 36, 35, 34, 33, 32, 0}
	g722wl   = [8]int{-60, -30, 58, 172, 334, 538, 1198, 3042}
	g722rl42 = [16]int{0, 7, 6, 5, 4, 3, 2, 1, 7, 6, 5, 4, 3, 2, 1, 0}
	g722ilb  = [32]int{2048, 2093, 2139, 2186, 2233, 2282, 2332, 2383, 2435, 2489, 2543, 2599, 2656,
		2714, 2774, 2834, 2896, 2960, 3025, 3091, 3158, 3228, 3298, 3371, 3444, 3520, 3597, 3676,
		3756, 3838, 3922, 4008}
	g722qm4 = [16]int{0, -20456, -12896, -8968, -6288, -4240, -2584, -1200,
		20456, 12896, 8968, 6288, 4240, 2584, 1200, 0}
	g722qm6 = [64]int{
		-136, -136, -136, -136, -24808, -21904, -19008, -16704,
		-14984, -13512, -12280, -11192, -10232, -9360, -8576, -7856,
		-7192, -6576, -6000, -5456, -4944, -4464, -4008, -3576,
		-3168, -2776, -2400, -2032, -1688, -1360, -1040, -728,
		24808, 21904, 19008, 16704, 14984, 13512, 12280, 11192,
		10232, 9360, 8576, 7856, 7192, 6576, 6000, 5456,
		4944, 4464, 4008, 3576, 3168, 2776, 2400, 2032,
		1688, 1360, 1040, 728, 432, 136, -432, -136}
	g722qm2 = [4]int{-7408, -1616, 7408, 1616}
	g722qmf = [12]int{3, -11, 12, 32, -210, 951, 3876, -805, 362, -156, 53, -11}
	g722ihn = [3]int{0, 1, 0}
	g722ihp = [3]int{0, 3, 2}
	g722wh  = [3]int{0, -214, 798}
	g722rh2 = [4]int{2, 1, 2, 1}
)

func sat16(x int) int {
	if x > 32767 {
		return 32767
	}
	if x < -32768 {
		return -32768
	}
	return x
}

// g722Band is the adaptive predictor and quantizer scale of one band.
type g722Band struct {
	s, sp, sz int
	r, a, ap  [3]int
	p         [3]int
	d, b, bp  [7]int
	sg        [7]int
	nb, det   int
}

// update runs block 4: reconstruction and the predictor's adaptation, for
// the quantized difference d.
func (s *g722Band) update(d int) {
	// RECONS, PARREC
	s.d[0] = d
	s.r[0] = sat16(s.s + d)
	s.p[0] = sat16(s.sz + d)

	// UPPOL2
	for i := 0; i < 3; i++ {
		s.sg[i] = s.p[i] >> 15
	}
	wd1 := sat16(s.a[1] << 2)
	wd2 := wd1
	if s.sg[0] == s.sg[1] {
		wd2 = -wd1
	}
	if wd2 > 32767 {
		wd2 = 32767
	}
	wd3 := -128
	if s.sg[0] == s.sg[2] {
		wd3 = 128
	}
	wd3 += wd2 >> 7
	wd3 += (s.a[2] * 32512) >> 15
	if wd3 > 12288 {
		wd3 = 12288
	} else if wd3 < -12288 {
		wd3 = -12288
	}
	s.ap[2] = wd3

	// UPPOL1
	s.sg[0] = s.p[0] >> 15
	s.sg[1] = s.p[1] >> 15
	wd1 = -192
	if s.sg[0] == s.sg[1] {
		wd1 = 192
	}
	wd2 = (s.a[1] * 32640) >> 15
	s.ap[1] = sat16(wd1 + wd2)
	wd3 = sat16(15360 - s.ap[2])
	if s.ap[1] > wd3 {
		s.ap[1] = wd3
	} else if s.ap[1] < -wd3 {
		s.ap[1] = -wd3
	}

	// UPZERO
	wd1 = 128
	if d == 0 {
		wd1 = 0
	}
	s.sg[0] = d >> 15
	for i := 1; i < 7; i++ {
		s.sg[i] = s.d[i] >> 15
		wd2 = -wd1
		if s.sg[i] == s.sg[0] {
			wd2 = wd1
		}
		wd3 = (s.b[i] * 32640) >> 15
		s.bp[i] = sat16(wd2 + wd3)
	}

	// DELAYA
	for i := 6; i > 0; i-- {
		s.d[i] = s.d[i-1]
		s.b[i] = s.bp[i]
	}
	for i := 2; i > 0; i-- {
		s.r[i] = s.r[i-1]
		s.p[i] = s.p[i-1]
		s.a[i] = s.ap[i]
	}

	// FILTEP
	wd1 = sat16(s.r[1] + s.r[1])
	wd1 = (s.a[1] * wd1) >> 15
	wd2 = sat16(s.r[2] + s.r[2])
	wd2 = (s.a[2] * wd2) >> 15
	s.sp = sat16(wd1 + wd2)

	// FILTEZ
	s.sz = 0
	for i := 6; i > 0; i-- {
		wd1 = sat16(s.d[i] + s.d[i])
		s.sz += (s.b[i] * wd1) >> 15
	}
	s.sz = sat16(s.sz)

	// PREDIC
	s.s = sat16(s.sp + s.sz)
}

// scaleLow runs LOGSCL and SCALEL for the low band's 4-bit code.
func (s *g722Band) scaleLow(ril int) {
	nb := (s.nb*127)>>7 + g722wl[g722rl42[ril]]
	if nb < 0 {
		nb = 0
	} else if nb > 18432 {
		nb = 18432
	}
	s.nb = nb
	s.det = g722scale(nb, 8)
}

// scaleHigh runs LOGSCH and SCALEH for the high band's 2-bit code.
func (s *g722Band) scaleHigh(ihigh int) {
	nb := (s.nb*127)>>7 + g722wh[g722rh2[ihigh]]
	if nb < 0 {
		nb = 0
	} else if nb > 22528 {
		nb = 22528
	}
	s.nb = nb
	s.det = g722scale(nb, 10)
}

func g722scale(nb, shift int) int {
	wd1 := (nb >> 6) & 31
	wd2 := shift - (nb >> 11)
	if wd2 < 0 {
		return (g722ilb[wd1] << -wd2) << 2
	}
	return (g722ilb[wd1] >> wd2) << 2
}

// G722Encoder codes 16 kHz PCM16 as G.722 at 64 kbit/s. The zero value is
// not ready; use NewG722Encoder. It keeps state across calls, one per stream.
type G722Encoder struct {
	x    [24]int
	band [2]g722Band
	odd  bool
	held int16
}

func NewG722Encoder() *G722Encoder {
	e := &G722Encoder{}
	e.band[0].det = 32
	e.band[1].det = 8
	return e
}

// Encode appends one byte per two samples to out. An odd sample is kept for
// the next call.
func (e *G722Encoder) Encode(in []int16, out []byte) []byte {
	for _, v := range in {
		if !e.odd {
			e.held, e.odd = v, true
			continue
		}
		e.odd = false
		out = append(out, e.pair(e.held, v))
	}
	return out
}

func (e *G722Encoder) pair(s0, s1 int16) byte {
	// Transmit QMF; every other output is discarded.
	copy(e.x[:22], e.x[2:])
	e.x[22], e.x[23] = int(s0), int(s1)
	sumeven, sumodd := 0, 0
	for i := 0; i < 12; i++ {
		sumodd += e.x[2*i] * g722qmf[i]
		sumeven += e.x[2*i+1] * g722qmf[11-i]
	}
	xlow := (sumeven + sumodd) >> 14
	xhigh := (sumeven - sumodd) >> 14

	// Low band: SUBTRA, QUANTL, INVQAL, then the scale and predictor.
	lo := &e.band[0]
	el := sat16(xlow - lo.s)
	wd := el
	if el < 0 {
		wd = -(el + 1)
	}
	i := 1
	for ; i < 30; i++ {
		if wd < (g722q6[i]*lo.det)>>12 {
			break
		}
	}
	ilow := g722ilp[i]
	if el < 0 {
		ilow = g722iln[i]
	}
	ril := ilow >> 2
	dlow := (lo.det * g722qm4[ril]) >> 15
	lo.scaleLow(ril)
	lo.update(dlow)

	// High band: SUBTRA, QUANTH, INVQAH, then the scale and predictor.
	hi := &e.band[1]
	eh := sat16(xhigh - hi.s)
	wd = eh
	if eh < 0 {
		wd = -(eh + 1)
	}
	mih := 1
	if wd >= (564*hi.det)>>12 {
		mih = 2
	}
	ihigh := g722ihp[mih]
	if eh < 0 {
		ihigh = g722ihn[mih]
	}
	dhigh := (hi.det * g722qm2[ihigh]) >> 15
	hi.scaleHigh(ihigh)
	hi.update(dhigh)

	return byte(ihigh<<6 | ilow)
}

// G722Decoder turns G.722 at 64 kbit/s back into 16 kHz PCM16. Use
// NewG722Decoder; it keeps state across calls, one per stream.
type G722Decoder struct {
	x    [24]int
	band [2]g722Band
}

func NewG722Decoder() *G722Decoder {
	d := &G722Decoder{}
	d.band[0].det = 32
	d.band[1].det = 8
	return d
}

// Decode appends two samples per byte to out.
func (d *G722Decoder) Decode(in []byte, out []int16) []int16 {
	for _, code := range in {
		ilow := int(code & 0x3F)
		ihigh := int(code>>6) & 3

		// Low band: INVQBL, RECONS, LIMIT for the output; INVQAL and the
		// predictor from the 4-bit code, as the encoder has it.
		lo := &d.band[0]
		rlow := lo.s + (lo.det*g722qm6[ilow])>>15
		if rlow > 16383 {
			rlow = 16383
		} else if rlow < -16384 {
			rlow = -16384
		}
		ril := ilow >> 2
		dlow := (lo.det * g722qm4[ril]) >> 15
		lo.scaleLow(ril)
		lo.update(dlow)

		// High band: INVQAH, RECONS, LIMIT.
		hi := &d.band[1]
		dhigh := (hi.det * g722qm2[ihigh]) >> 15
		rhigh := dhigh + hi.s
		if rhigh > 16383 {
			rhigh = 16383
		} else if rhigh < -16384 {
			rhigh = -16384
		}
		hi.scaleHigh(ihigh)
		hi.update(dhigh)

		// Receive QMF.
		copy(d.x[:22], d.x[2:])
		d.x[22], d.x[23] = rlow+rhigh, rlow-rhigh
		xout1, xout2 := 0, 0
		for i := 0; i < 12; i++ {
			xout2 += d.x[2*i] * g722qmf[i]
			xout1 += d.x[2*i+1] * g722qmf[11-i]
		}
		out = append(out, int16(sat16(xout1>>11)), int16(sat16(xout2>>11)))
	}
	return out
}
