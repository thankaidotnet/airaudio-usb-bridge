package main

import (
	"encoding/binary"
	"math"
)

// The 5.1 layout derives FL FR FC LFE BL BR from stereo at the output rate.
// One 5.1 frame travels as three stereo frames, the pairs FL FR, FC LFE and
// BL BR, which is the WAV channel order.
//
// The fronts are the stereo frames untouched. The rears carry only what
// differs between left and right, so anything mixed equally into both, such
// as dialogue, stays in front. The sub carries the low end of their average.
// The centre stays silent: a derived centre would have to come out of the
// fronts, and the fronts must stay the stereo output.
const (
	surroundPairs = 3
	// k in BL = L - kR and BR = R - kL. 1 cancels the centre of the mix.
	rearCancel   = 1.0
	rearCornerHz = 7000.0 // second-order Butterworth low-pass on each rear
	subCornerHz  = 100.0  // fourth-order Butterworth low-pass on (L+R)/2
)

// Olli Niemitalo's 4+4 IIR Hilbert pair, with one extra sample on the first
// chain. From 20 Hz to 21 kHz the relative phase is within 0.71 degrees of
// quadrature (90 degrees) at 44.1 kHz and 1.65 degrees at 48 kHz. Without
// the pair, the opposite rear signals cancel when summed with equal paths.
var quadrature = [2][4]float64{
	{0.6923878, 0.9360654322959, 0.9882295226860, 0.9987488452737},
	{0.4021921162426, 0.8561710882420, 0.9722909545651, 0.9952884791278},
}

// The levels and the rear delay depend on the speakers and the room. run
// replaces these from the command line before serving.
//
// The default -12 dB rear level leaves headroom for ordinary material.
// L - R can reach twice full scale and phase rotation can raise peaks
// further. The output clamps those peaks to the 16-bit limits.
type surroundTuning struct {
	rearDB, subDB float64
	rearDelayMS   int
}

var surround = surroundTuning{rearDB: -12, subDB: -6, rearDelayMS: 12}

// A decaying filter fed digital silence shrinks into subnormal numbers and
// can stay there forever, since the smallest one times a coefficient rounds
// back to itself. A console sends digital silence for hours. Anything this
// far below one 16-bit step is zero.
const rest = 1e-18

func settle(y float64) float64 {
	if y > -rest && y < rest {
		return 0
	}
	return y
}

func rearDelay(rate, ms int) int {
	return (rate*ms + 500) / 1000
}

// The extensible format states the channel order in its mask instead of
// leaving a reader to guess it from the channel count.
func surroundHeader(rate int) [68]byte {
	const channels, blockAlign = 6, 6 * 2
	var h [68]byte
	copy(h[:], "RIFF")
	binary.LittleEndian.PutUint32(h[4:], 0xffffffff)
	copy(h[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(h[16:], 40)
	binary.LittleEndian.PutUint16(h[20:], 0xfffe) // WAVE_FORMAT_EXTENSIBLE
	binary.LittleEndian.PutUint16(h[22:], channels)
	binary.LittleEndian.PutUint32(h[24:], uint32(rate))
	binary.LittleEndian.PutUint32(h[28:], uint32(rate*blockAlign))
	binary.LittleEndian.PutUint16(h[32:], blockAlign)
	binary.LittleEndian.PutUint16(h[34:], 16)
	binary.LittleEndian.PutUint16(h[36:], 22)   // extension size
	binary.LittleEndian.PutUint16(h[38:], 16)   // valid bits
	binary.LittleEndian.PutUint32(h[40:], 0x3f) // FL FR FC LFE BL BR
	// KSDATAFORMAT_SUBTYPE_PCM
	copy(h[44:], "\x01\x00\x00\x00\x00\x00\x10\x00\x80\x00\x00\xaa\x00\x38\x9b\x71")
	copy(h[60:], "data")
	binary.LittleEndian.PutUint32(h[64:], 0xffffffff)
	return h
}

type biquad struct{ b0, b1, b2, a1, a2, s1, s2 float64 }

// The cookbook low-pass: a second-order analog section through the bilinear
// transform, prewarped at the corner, which stays below Nyquist.
func lowpass(rate, corner, q float64) biquad {
	w := 2 * math.Pi * min(corner, 0.45*rate) / rate
	cos, alpha := math.Cos(w), math.Sin(w)/(2*q)
	b := (1 - cos) / 2 / (1 + alpha)
	return biquad{b0: b, b1: 2 * b, b2: b, a1: -2 * cos / (1 + alpha), a2: (1 - alpha) / (1 + alpha)}
}

func (q *biquad) step(x float64) float64 {
	y := settle(q.b0*x + q.s1)
	q.s1 = q.b1*x - q.a1*y + q.s2
	q.s2 = q.b2*x - q.a2*y
	return y
}

// (p - z⁻²) / (1 - p z⁻²)
type allpass struct{ p, x1, x2, y1, y2 float64 }

func (s *allpass) step(x float64) float64 {
	y := settle(s.p*(x+s.y2) - s.x2)
	s.x1, s.x2 = x, s.x1
	s.y1, s.y2 = y, s.y1
	return y
}

type split struct {
	sub, rear [2]biquad
	phase     [2][4]allpass
	held      float64 // the first chain's extra sample
}

type upmix struct {
	split, fresh      split
	rearGain, subGain float64
	delay             []frame // rear pairs, a ring one longer than the delay
	pos               int
}

// A nil upmix is the stereo layout.
func newUpmix(rate int, t surroundTuning) *upmix {
	fs := float64(rate)
	u := &upmix{
		rearGain: math.Pow(10, t.rearDB/20),
		subGain:  math.Pow(10, t.subDB/20),
		delay:    make([]frame, rearDelay(rate, t.rearDelayMS)+1),
	}
	u.split.sub = [2]biquad{
		lowpass(fs, subCornerHz, 1/(2*math.Cos(math.Pi/8))),
		lowpass(fs, subCornerHz, 1/(2*math.Cos(3*math.Pi/8))),
	}
	rear := lowpass(fs, rearCornerHz, math.Sqrt2/2)
	u.split.rear = [2]biquad{rear, rear}
	for c, chain := range quadrature {
		for i, a := range chain {
			u.split.phase[c][i].p = a * a
		}
	}
	u.fresh = u.split
	return u
}

func (u *upmix) pairs() int {
	if u == nil {
		return 1
	}
	return surroundPairs
}

func (u *upmix) reset() {
	if u != nil {
		u.split = u.fresh
		clear(u.delay)
		u.pos = 0
	}
}

// dst is reusable scratch space. The stereo layout returns the original frames.
func (u *upmix) process(src, dst []frame) []frame {
	if u == nil {
		return src
	}
	s := &u.split
	dst = dst[:0]
	for _, f := range src {
		l, r := float64(f[0]), float64(f[1])
		lfe := s.sub[1].step(s.sub[0].step((l + r) / 2))
		bl := s.rear[0].step(l - rearCancel*r)
		br := s.rear[1].step(r - rearCancel*l)
		for i := range s.phase[0] {
			bl = s.phase[0][i].step(bl)
			br = s.phase[1][i].step(br)
		}
		bl, s.held = s.held, bl
		u.delay[u.pos] = frame{quantize(u.rearGain * bl), quantize(u.rearGain * br)}
		u.pos++
		if u.pos == len(u.delay) {
			u.pos = 0
		}
		dst = append(dst, f, frame{0, quantize(u.subGain * lfe)}, u.delay[u.pos])
	}
	return dst
}
