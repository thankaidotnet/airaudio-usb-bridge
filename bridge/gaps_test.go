package main

import (
	"context"
	"math/rand"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

const period = 5 * time.Millisecond // 240 frames at 48 kHz

// stream delivers 240 frames every period from at, for length, each read
// late by jitter(); shift moves every read after it by that much (sound that
// never arrived). It returns the time of the next read.
func stream(g *gapMeter, at time.Time, length time.Duration, jitter func() time.Duration) time.Time {
	for end := at.Add(length); at.Before(end); at = at.Add(period) {
		g.delivered(at.Add(jitter()), 240, 48000)
	}
	return at
}

func onTime() time.Duration { return 0 }

func gapsOf(t *testing.T, name string, g *gapMeter, want uint64, lengthMS ...int64) {
	t.Helper()
	if n := g.count.Load(); n != want {
		t.Errorf("%s: %d gaps, want %d", name, n, want)
	}
	if len(lengthMS) > 0 {
		if got := g.lastUS.Load(); got < lengthMS[0]*1000-1000 || got > lengthMS[0]*1000+1000 {
			t.Errorf("%s: last gap %d µs, want about %d ms", name, got, lengthMS[0])
		}
	}
}

func TestGapMeter(t *testing.T) {
	quietLog(t)
	start := time.Now()

	var g gapMeter
	stream(&g, start, 10*time.Second, onTime)
	gapsOf(t, "steady", &g, 0)

	// 4 ms of sound never arrive: every later read comes 4 ms later.
	g = gapMeter{}
	at := stream(&g, start, 5*time.Second, onTime) // past the grace
	stream(&g, at.Add(4*time.Millisecond), 3*time.Second, onTime)
	gapsOf(t, "4 ms lost", &g, 1, 4)

	// A delay that the buffer makes up: one read 15 ms late, then the
	// waiting periods at once, then the old pace.
	g = gapMeter{}
	at = stream(&g, start, 5*time.Second, onTime) // past the grace
	late := at.Add(15 * time.Millisecond)
	for range 4 {
		g.delivered(late, 240, 48000)
		at = at.Add(period)
	}
	stream(&g, at, 3*time.Second, onTime)
	gapsOf(t, "delay made up", &g, 0)

	// The USB case: event handling held up for 20 ms after the last read
	// with 16 ms of requests queued. 16 ms arrive at once afterwards, 4 ms
	// never do.
	g = gapMeter{}
	at = stream(&g, start, 5*time.Second, onTime) // past the grace
	burst := at.Add(20*time.Millisecond - period)
	g.delivered(burst, 240, 48000)
	g.delivered(burst, 240, 48000)
	g.delivered(burst, 240, 48000)
	g.delivered(burst, 48, 48000) // 3 periods and 1 ms
	stream(&g, burst.Add(period), 3*time.Second, onTime)
	gapsOf(t, "USB requests ran out", &g, 1, 4)

	// The host stops its stream for two seconds and starts again: a pause.
	g = gapMeter{}
	at = stream(&g, start, 5*time.Second, onTime) // past the grace
	stream(&g, at.Add(2*time.Second), 3*time.Second, onTime)
	gapsOf(t, "pause", &g, 0)

	// Host and phone clocks 200 ppm apart, either way, for a minute.
	for _, ppm := range []float64{200, -200} {
		g = gapMeter{}
		step := time.Duration(float64(period) * (1 + ppm/1e6))
		at = start
		for range 12000 {
			g.delivered(at, 240, 48000)
			at = at.Add(step)
		}
		gapsOf(t, "clock drift", &g, 0)
	}

	// Scheduling jitter up to 3 ms on every read, for a minute.
	g = gapMeter{}
	r := rand.New(rand.NewSource(1))
	stream(&g, start, time.Minute, func() time.Duration { return time.Duration(r.Int63n(int64(3 * time.Millisecond))) })
	gapsOf(t, "jitter", &g, 0)

	// A reset (an overrun of the daemon's own) is not the host's gap.
	g = gapMeter{}
	at = stream(&g, start, 5*time.Second, onTime) // past the grace
	g.reset()
	stream(&g, at.Add(30*time.Millisecond), 3*time.Second, onTime)
	gapsOf(t, "reset", &g, 0)
}

// Sound lost in pieces too small to count on their own adds up; a slow
// clock difference does not; a lasting step in read latency counts once.
func TestGapMeterSmallLossesAndSteps(t *testing.T) {
	quietLog(t)
	start := time.Now()
	var g gapMeter
	at := start
	for range 60 {
		at = stream(&g, at, time.Second, onTime)
		at = at.Add(2 * time.Millisecond) // 2 ms lost every second
	}
	if lost := g.lostUS.Load(); g.count.Load() < 20 || lost < 100_000 || lost > 125_000 {
		t.Fatalf("2 ms a second for a minute: %d gaps, %d µs", g.count.Load(), lost)
	}
	g = gapMeter{}
	step := time.Duration(float64(period) * (1 + 250e-6))
	at = start
	for range 24000 { // two minutes, the host 250 ppm slower
		g.delivered(at, 240, 48000)
		at = at.Add(step)
	}
	gapsOf(t, "250 ppm for two minutes", &g, 0)
	g = gapMeter{}
	at = stream(&g, start, 5*time.Second, onTime) // past the grace
	stream(&g, at, 5*time.Second, func() time.Duration { return 3 * time.Millisecond })
	gapsOf(t, "a lasting 3 ms rise in read latency (counted, though nothing was lost)", &g, 1, 3)
}

// The largest lateness of the last minute shows how late sound arrived,
// whether or not it caught up.
func TestGapMeterLateness(t *testing.T) {
	var g gapMeter
	at := stream(&g, time.Now(), 3*time.Second, onTime)
	late := at.Add(40 * time.Millisecond) // a 40 ms stall that the buffer makes up
	for range 9 {
		g.delivered(late, 240, 48000)
		at = at.Add(period)
	}
	at = stream(&g, at, 3*time.Second, onTime)
	if got := g.maxLateness(at); got < 39*time.Millisecond || got > 41*time.Millisecond || g.count.Load() != 0 {
		t.Fatalf("largest lateness %v, %d gaps", got, g.count.Load())
	}
	if got := g.maxLateness(at.Add(61 * time.Second)); got != 0 {
		t.Fatalf("a minute later: %v", got)
	}
}

func TestGapMeterLastMinute(t *testing.T) {
	quietLog(t)
	var g gapMeter
	at := stream(&g, time.Now(), 5*time.Second, onTime) // past the grace
	for range 3 {
		at = stream(&g, at, 2*time.Second, onTime)
		at = at.Add(5 * time.Millisecond)
	}
	at = stream(&g, at, 2*time.Second, onTime)
	if n := g.lastMinute(at); n != 3 || g.count.Load() != 3 || g.lostUS.Load() < 13000 || g.lostUS.Load() > 17000 {
		t.Fatalf("%d in the last minute, %d in all, %d µs", n, g.count.Load(), g.lostUS.Load())
	}
	if n := g.lastMinute(at.Add(61 * time.Second)); n != 0 {
		t.Fatalf("%d in the minute after", n)
	}
}

func TestGapMeterAllocatesNothing(t *testing.T) {
	var g gapMeter
	at := time.Now()
	if n := testing.AllocsPerRun(5000, func() {
		g.delivered(at, 240, 48000)
		at = at.Add(period)
	}); n != 0 {
		t.Fatalf("%v allocations per read", n)
	}
}

// gappySource delivers a period every 5 ms of the test clock; at the reads
// listed in loseAt, 4 ms of sound never arrive.
type gappySource struct {
	reads             int
	loseAt, overrunAt []int
}

func (s *gappySource) Format() format     { return format{rate: 48000, period: 240, periods: 4} }
func (s *gappySource) Close() error       { return nil }
func (s *gappySource) label() sourceLabel { return sourceLabel{kind: "test"} }
func (s *gappySource) ReadFrames(dst []frame) (int, error) {
	s.reads++
	wait := period
	if slices.Contains(s.loseAt, s.reads) {
		wait += 4 * time.Millisecond
	}
	if slices.Contains(s.overrunAt, s.reads) {
		// The daemon was late and lost 30 ms itself: an overrun, not a gap.
		time.Sleep(30 * time.Millisecond)
		return 0, errOverrun
	}
	time.Sleep(wait)
	return len(dst), nil
}

// Through the capture loop, on the test clock: gaps are counted, reported in
// the status, and turned into a message when there are several in a minute.
func TestCaptureCountsInputGaps(t *testing.T) {
	quietLog(t)
	synctest.Test(t, func(t *testing.T) {
		r := newRing(1920)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		src := &gappySource{loseAt: []int{800, 1400, 2000}}
		capture(ctx, r, func() (source, error) { return src, nil }, false, 0)
		s := &statusSource{started: time.Now(), ring: r, rate: 48000}
		in := s.report(time.Now()).Input
		if in.Gaps != 3 || in.LostMS < 10 || in.LostMS > 14 || in.LastGapMS < 3 || in.LastGapMS > 5 || in.GapsLastMinute != 3 || in.LastGapAgeS == nil {
			t.Fatalf("%+v", in)
		}
		msgs := s.report(time.Now()).Messages
		if !slices.ContainsFunc(msgs, func(m message) bool { return m.Code == "input_gaps" }) {
			t.Fatalf("no input_gaps message: %v", msgs)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		r := newRing(1920)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		src := &gappySource{overrunAt: []int{500, 1100}}
		capture(ctx, r, func() (source, error) { return src, nil }, false, 0)
		if n, o := r.gaps.count.Load(), r.snapshot().overruns; n != 0 || o != 2 {
			t.Fatalf("%d gaps and %d overruns for two overruns", n, o)
		}
	})
}

// In the first seconds of a flow nothing counts: a host starting its stream
// settles its timing then. The same loss later counts. An overrun starts a
// new flow, with its own grace.
func TestGapMeterGraceAtFlowStart(t *testing.T) {
	quietLog(t)
	for _, tc := range []struct {
		loseAt, overrunAt []int
		want              uint64
	}{
		{[]int{100, 300, 500}, nil, 0}, // at 0.5, 1.5 and 2.5 s
		{[]int{700}, nil, 1},           // at 3.5 s
		{[]int{1300}, []int{1000}, 0},  // 1.5 s after an overrun
	} {
		synctest.Test(t, func(t *testing.T) {
			r := newRing(1920)
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			capture(ctx, r, func() (source, error) { return &gappySource{loseAt: tc.loseAt, overrunAt: tc.overrunAt}, nil }, false, 0)
			if n := r.gaps.count.Load(); n != tc.want {
				t.Errorf("losses at reads %v: %d gaps, want %d", tc.loseAt, n, tc.want)
			}
		})
	}
}
