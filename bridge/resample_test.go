package main

import (
	"fmt"
	"math"
	"strings"
	"testing"
)

// tone is n frames of a sine at f Hz, amplitude amp, starting at phase 0,
// on both channels (the right one inverted), rounded to int16.
func tone(n int, f, rate, amp float64) []frame {
	out := make([]frame, n)
	for i := range out {
		v := int16(math.Round(amp * math.Sin(2*math.Pi*f*float64(i)/rate)))
		out[i] = frame{v, -v}
	}
	return out
}

// fit finds the sine at f Hz in ch of the frames from start on by least
// squares: its amplitude, its phase (of a sine) and the power of what is
// left. The first and last 1000 frames are left out (the filter's edges).
func fit(frames []frame, ch int, f, rate float64) (amp, phase, rest float64) {
	var ss, sc, cc, ys, yc float64
	lo, hi := 1000, len(frames)-1000
	for i := lo; i < hi; i++ {
		s, c := math.Sin(2*math.Pi*f*float64(i)/rate), math.Cos(2*math.Pi*f*float64(i)/rate)
		y := float64(frames[i][ch])
		ss, sc, cc, ys, yc = ss+s*s, sc+s*c, cc+c*c, ys+y*s, yc+y*c
	}
	det := ss*cc - sc*sc
	a, b := (ys*cc-yc*sc)/det, (yc*ss-ys*sc)/det
	for i := lo; i < hi; i++ {
		s, c := math.Sin(2*math.Pi*f*float64(i)/rate), math.Cos(2*math.Pi*f*float64(i)/rate)
		e := float64(frames[i][ch]) - a*s - b*c
		rest += e * e
	}
	return math.Hypot(a, b), math.Atan2(b, a), rest / float64(hi-lo)
}

func resample(in []frame, from, to int) []frame {
	var out []frame
	r := newFilter(from, to).stream()
	for start := 0; start < len(in); start += 137 { // odd chunks, as reads come
		out = append(out, r.process(in[start:min(start+137, len(in))], nil)...)
	}
	return out
}

func db(x float64) float64 { return 20 * math.Log10(x) }

// The quality targets for 48 kHz to 44.1 kHz, each measured with a generated
// signal. The figures are logged for README.md.
func TestResamplerQuality(t *testing.T) {
	const amp = 16384 // -6 dBFS
	var report strings.Builder
	worstPass := 0.0
	for f := 100.0; f <= 16000; f += 100 {
		got, _, _ := fit(resample(tone(24000, f, 48000, amp), 48000, 44100), 0, f, 44100)
		worstPass = math.Max(worstPass, math.Abs(db(got/amp)))
	}
	fmt.Fprintf(&report, "level 100 Hz to 16 kHz: within %.3f dB\n", worstPass)
	if worstPass > 0.1 {
		t.Errorf("passband: %.3f dB", worstPass)
	}
	for _, f := range []float64{18000, 19000, 20000} {
		got, _, _ := fit(resample(tone(24000, f, 48000, amp), 48000, 44100), 0, f, 44100)
		fmt.Fprintf(&report, "level at %.0f Hz: %.2f dB\n", f, db(got/amp))
		if f == 19000 && db(got/amp) < -1 {
			t.Errorf("19 kHz: %.2f dB", db(got/amp))
		}
	}
	// 22.05 to 24 kHz in would fold to 22.05 down to 20.1 kHz out.
	worstFold := -200.0
	for f := 22060.0; f < 24000; f += 10 { // 22050 itself would fold onto Nyquist
		alias := 44100 - f
		got, _, _ := fit(resample(tone(24000, f, 48000, amp), 48000, 44100), 0, alias, 44100)
		worstFold = math.Max(worstFold, db(got/amp))
	}
	fmt.Fprintf(&report, "folding (22.05 to 24 kHz in): at least %.1f dB down\n", -worstFold)
	if worstFold > -60 {
		t.Errorf("folding: %.1f dB", worstFold)
	}
	// Everything but the tone, images, folding and rounding included, for a
	// 1 kHz tone at full scale (amplitude 32000, so that the filter's ripple
	// cannot reach the clamp), relative to full scale.
	out := resample(tone(96000, 1000, 48000, 32000), 48000, 44100)
	got, _, rest := fit(out, 0, 1000, 44100)
	other := 10 * math.Log10(rest/(32767.0*32767/2))
	fmt.Fprintf(&report, "1 kHz full scale: level %.3f dB, everything else %.1f dB below full scale\n", db(got/32000), -other)
	if other > -90 {
		t.Errorf("1 kHz: everything else at %.1f dB", other)
	}
	t.Logf("48 kHz to 44.1 kHz:\n%s", report.String())
}

// DC passes exactly; a full-scale square wave is clamped, never wrapped.
func TestResamplerDCAndClamp(t *testing.T) {
	for _, v := range []int16{12345, -32768, 32767, -1} {
		in := make([]frame, 4800)
		for i := range in {
			in[i] = frame{v, -v}
		}
		out := resample(in, 48000, 44100)
		for _, f := range out[100:] {
			if f[0] != v {
				t.Fatalf("DC %d came out as %d", v, f[0])
			}
		}
	}
	in := make([]frame, 48000)
	for i := range in {
		v := int16(32767)
		if i/240%2 == 1 {
			v = -32768
		}
		in[i] = frame{v, v}
	}
	out := resample(in, 48000, 44100)
	peak := 0
	for i, f := range out[1000:] {
		peak = max(peak, int(f[0]))
		// Away from the edges every sample keeps the sign of its half wave.
		pos := (i + 1000) * 48000 / 44100 // input index of this output
		if pos%240 > 40 && pos%240 < 200 && (f[0] > 0) != (pos/240%2 == 0) {
			t.Fatalf("output %d wrapped: %d", i+1000, f[0])
		}
	}
	if peak != 32767 {
		t.Fatalf("square wave peak %d, want 32767 from the clamp", peak)
	}
}

// Linear phase: the delay is the same at every frequency. It is measured as
// the slope of the phase between two close frequencies, and it is what the
// design says: row p is centred (taps-2)/2 + (p+0.5)/rows input samples back,
// and output j is taken 1 - step/phases input samples after its phase is
// reached.
func TestResamplerDelay(t *testing.T) {
	delay := func(f float64) float64 {
		_, p1, _ := fit(resample(tone(48000, f, 48000, 16384), 48000, 44100), 0, f, 44100)
		_, p2, _ := fit(resample(tone(48000, f+50, 48000, 16384), 48000, 44100), 0, f+50, 44100)
		dp := math.Remainder(p1-p2, 2*math.Pi)
		return dp / (2 * math.Pi * 50) * 48000 // in input samples
	}
	var got []float64
	for _, f := range []float64{500, 4000, 10000, 15000} {
		got = append(got, delay(f))
	}
	for _, d := range got {
		if math.Abs(d-got[0]) > 0.01 {
			t.Fatalf("delay depends on frequency: %v input samples", got)
		}
	}
	f := newFilter(48000, 44100)
	want := float64(f.taps-2)/2 + 0.5/float64(f.rows) + 1 - float64(f.step)/float64(f.phases)
	t.Logf("delay %.3f input samples (%.2f output samples, %.3f ms); design %.3f", got[0], got[0]*44100/48000, got[0]/48, want)
	if math.Abs(got[0]-want) > 0.01 {
		t.Fatalf("delay %.3f input samples, want %.3f", got[0], want)
	}
	old := newOldFilter(48000, 44100)
	t.Logf("0.2.3: %.3f input samples (%.3f ms)", float64(old.taps-1)/2+1-float64(old.step)/float64(old.phases), (float64(old.taps-1)/2+1-float64(old.step)/float64(old.phases))/48)
}

// The other source rates (8 to 192 kHz) resample to 44.1 kHz too: the right
// count, a 1 kHz tone at its level, and little else. Rates with more than
// 512 phases (47999 Hz here) take the nearest of 512, at most 1/1024 of an
// input sample off, which costs them some 10 dB of that floor.
func TestResamplerOtherRates(t *testing.T) {
	for _, in := range []int{192000, 176400, 96000, 88200, 32000, 22050, 16000, 8000, 47999} {
		r := newFilter(in, 44100)
		src := tone(in, 1000, float64(in), 16384) // one second
		out := resample(src, in, 44100)
		if len(out) != 44100 {
			t.Errorf("%d Hz: %d frames from one second", in, len(out))
		}
		got, _, rest := fit(out, 0, 1000, 44100)
		other := 10 * math.Log10(rest/(16384.0*16384/2))
		t.Logf("%d Hz to 44.1 kHz: %d taps, %d rows, 1 kHz at %.3f dB, everything else %.1f dB below it", in, r.taps, r.rows, db(got/16384), -other)
		if math.Abs(db(got/16384)) > 0.1 || other > -70 {
			t.Errorf("%d Hz: 1 kHz at %.3f dB, everything else at %.1f dB", in, db(got/16384), other)
		}
	}
}

// Equal rates hand back the very frames they were given: ?rate=48000 from a
// 48 kHz source is bit for bit.
func TestResamplerEqualRates(t *testing.T) {
	in := tone(480, 1000, 48000, 32767)
	for _, rate := range []int{48000, 44100} {
		if f := newFilter(rate, rate); f != nil {
			t.Fatalf("%d Hz: a filter for equal rates", rate)
		}
		got := newFilter(rate, rate).stream().process(in, make([]frame, 0, 480))
		if len(got) != len(in) || &got[0] != &in[0] {
			t.Fatalf("%d Hz: equal rates copied or changed the frames", rate)
		}
	}
}

// One second of stereo through the resampler of 0.2.3 and through this one.
func BenchmarkResample(b *testing.B) {
	in := tone(48000, 997, 48000, 20000)
	out := make([]frame, 0, 44200)
	b.Run("old", func(b *testing.B) {
		r := newOldFilter(48000, 44100).stream()
		for b.Loop() {
			out = r.process(in, out)
		}
		b.ReportMetric(float64(b.Elapsed().Microseconds())/float64(b.N)/1000, "ms/s-of-audio")
	})
	b.Run("new", func(b *testing.B) {
		r := newFilter(48000, 44100).stream()
		for b.Loop() {
			out = r.process(in, out)
		}
		b.ReportMetric(float64(b.Elapsed().Microseconds())/float64(b.N)/1000, "ms/s-of-audio")
	})
}
