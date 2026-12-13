package main

import "math"

// The resampler is a polyphase Kaiser-windowed sinc in fixed point. A
// rational phase accumulator determines the exact output count across reads.
//
// For 48 kHz to 44.1 kHz it has 147 phases of 56 taps, Kaiser beta 7.25 and
// its cutoff at 20 kHz: level within 0.01 dB up to 16 kHz, 0.8 dB down at
// 19 kHz, anything that would fold below the output's Nyquist frequency
// (22.05 to 24 kHz in) at least 74 dB down, everything but a full-scale
// 1 kHz tone 93 dB below full scale, linear phase, a delay of 26.9 input
// samples (0.56 ms). The tests in resample_test.go measure each of these;
// README.md has the table.
//
// Arithmetic: coefficients in Q30 (each phase sums to exactly 1 << 30, so
// DC passes unchanged), the history as the int16 frames themselves, both
// channels in one pass, two accumulators per channel in int64, which can
// neither overflow (|sum| < 2^51) nor round differently between machines.
// Rounding happens once per output sample.
type filter struct {
	step, phases, taps, rows int
	coeff                    []int32 // rows of taps, one row per sub-sample delay
}

const (
	resampleTaps   = 56     // per phase at 48 to 44.1 kHz; scaled for other ratios
	resampleBeta   = 7.25   // Kaiser window
	resampleCutoff = 0.9070 // of the lower Nyquist frequency: 20 kHz at 44.1 kHz
	resampleRows   = 512    // phases kept for ratios with little common divisor
	coeffOne       = 1 << 30
)

func newFilter(in, out int) *filter {
	if in == out {
		return nil
	}
	a, b := in, out
	for b != 0 {
		a, b = b, a%b
	}
	f := &filter{step: in / a, phases: out / a}
	// The lower Nyquist frequency sets the cutoff; the transition band scales
	// with it, so the taps needed scale with in/min(in, out), relative to the
	// 48 to 44.1 kHz design. Even, for the two-way unrolled loop.
	lower := float64(min(in, out))
	f.taps = 2 * int(math.Ceil(resampleTaps*(float64(in)/lower)/(48000.0/44100)/2-1e-9))
	cutoff := resampleCutoff * lower / 2 / float64(in) // in cycles per input sample
	// 48 kHz to 44.1 kHz uses all 147 exact phases. Bound the table for
	// uncommon rates that have little or no common divisor.
	f.rows = min(f.phases, resampleRows)
	f.coeff = make([]int32, f.rows*f.taps)
	row := make([]float64, f.taps)
	for p := range f.rows {
		// Row p serves the outputs that fall p/rows to (p+1)/rows of an input
		// sample on (exactly p/rows when all phases are kept), so it is
		// centred on (p+0.5)/rows: half a row of constant delay at most. The
		// taps then span exactly the window's width, -taps/2 to taps/2.
		delay := float64(f.taps-2)/2 + (float64(p)+0.5)/float64(f.rows)
		var sum float64
		for k := range row {
			x := float64(k) - delay
			sinc := 2 * cutoff
			if x != 0 {
				sinc = math.Sin(2*math.Pi*cutoff*x) / (math.Pi * x)
			}
			// Kaiser window over the taps, centred on this row's delay.
			t := x / (float64(f.taps) / 2)
			row[k] = sinc * kaiser(t)
			sum += row[k]
		}
		// Normalise to exactly 1 in Q30: rounding errors go to the centre tap.
		out := f.coeff[p*f.taps : (p+1)*f.taps]
		var total int64
		for k, v := range row {
			out[k] = int32(math.Round(v / sum * coeffOne))
			total += int64(out[k])
		}
		out[f.taps/2] += int32(coeffOne - total)
	}
	return f
}

// kaiser is the Kaiser window at t in [-1, 1], zero outside.
func kaiser(t float64) float64 {
	if t <= -1 || t >= 1 {
		return 0
	}
	return bessel0(resampleBeta*math.Sqrt(1-t*t)) / bessel0(resampleBeta)
}

// bessel0 is the modified Bessel function of the first kind, order 0.
func bessel0(x float64) float64 {
	sum, term := 1.0, 1.0
	for k := 1; k < 40; k++ {
		term *= x / 2 / float64(k)
		sum += term * term
	}
	return sum
}

type resampler struct {
	*filter
	history    []frame // twice the taps, so that every window is contiguous
	pos, phase int
}

func (f *filter) stream() *resampler {
	r := &resampler{filter: f}
	if f != nil {
		r.history = make([]frame, 2*f.taps)
	}
	return r
}

func (r *resampler) reset() {
	clear(r.history)
	r.phase, r.pos = 0, 0
}

// dst is reusable scratch space. Equal rates return the original frames.
func (r *resampler) process(src, dst []frame) []frame {
	if r.filter == nil {
		return src
	}
	dst = dst[:0]
	taps := r.taps
	for _, sample := range src {
		if r.pos == 0 {
			r.pos = taps
		}
		r.pos--
		r.history[r.pos], r.history[r.pos+taps] = sample, sample
		r.phase += r.phases
		for r.phase >= r.step {
			r.phase -= r.step
			i := r.phase * r.rows / r.phases * taps
			row := r.coeff[i : i+taps]
			h := r.history[r.pos : r.pos+taps]
			h = h[:len(row)]
			var l0, r0, l1, r1 int64
			for k := 0; k < len(row)-1; k += 2 { // taps is even
				c0, c1 := int64(row[k]), int64(row[k+1])
				a, b := h[k], h[k+1]
				l0 += c0 * int64(a[0])
				r0 += c0 * int64(a[1])
				l1 += c1 * int64(b[0])
				r1 += c1 * int64(b[1])
			}
			dst = append(dst, frame{roundQ30(l0 + l1), roundQ30(r0 + r1)})
		}
	}
	return dst
}

// roundQ30 rounds a Q30 sum to the nearest sample and clamps it.
func roundQ30(sum int64) int16 {
	return int16(min(32767, max(-32768, (sum+coeffOne/2)>>30)))
}

// quantize rounds and clamps a sample computed in floating point (the
// surround mix).
func quantize(sample float64) int16 {
	return int16(min(32767, max(-32768, math.Round(sample))))
}
