package main

import "math"

// The resampler of 0.2.3 and before, kept for the comparison in
// BenchmarkResample: 192 taps, Blackman window, float64 with a conversion
// per tap and channel.
type oldFilter struct {
	step, phases, taps int
	coeff              [][]float64
}

func newOldFilter(in, out int) *oldFilter {
	a, b := in, out
	for b != 0 {
		a, b = b, a%b
	}
	f := &oldFilter{step: in / a, phases: out / a}
	ratio := math.Min(1, float64(out)/float64(in))
	f.taps = 2 * int(math.Ceil(88/ratio))
	cutoff := 0.45 * ratio
	f.coeff = make([][]float64, min(f.phases, 512))
	for p := range f.coeff {
		row := make([]float64, f.taps)
		delay := float64(f.taps-1)/2 + float64(p)/float64(len(f.coeff))
		var sum float64
		for k := range row {
			x := float64(k) - delay
			sinc := 2 * cutoff
			if x != 0 {
				sinc = math.Sin(2*math.Pi*cutoff*x) / (math.Pi * x)
			}
			angle := 2 * math.Pi * float64(k) / float64(f.taps-1)
			row[k] = sinc * (0.42 - 0.5*math.Cos(angle) + 0.08*math.Cos(2*angle))
			sum += row[k]
		}
		for k := range row {
			row[k] /= sum
		}
		f.coeff[p] = row
	}
	return f
}

type oldResampler struct {
	*oldFilter
	history    []frame
	pos, phase int
}

func (f *oldFilter) stream() *oldResampler {
	return &oldResampler{oldFilter: f, history: make([]frame, 2*f.taps)}
}

func (r *oldResampler) process(src, dst []frame) []frame {
	dst = dst[:0]
	for _, sample := range src {
		if r.pos == 0 {
			r.pos = r.taps
		}
		r.pos--
		r.history[r.pos], r.history[r.pos+r.taps] = sample, sample
		r.phase += r.phases
		for r.phase >= r.step {
			r.phase -= r.step
			row := r.coeff[r.phase*len(r.coeff)/r.phases]
			history := r.history[r.pos : r.pos+r.taps]
			var left, right float64
			for k, c := range row {
				left += c * float64(history[k][0])
				right += c * float64(history[k][1])
			}
			dst = append(dst, frame{quantize(left), quantize(right)})
		}
	}
	return dst
}
