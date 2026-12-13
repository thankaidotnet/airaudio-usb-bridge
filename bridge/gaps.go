package main

import (
	"context"
	"log"
	"math"
	"sync/atomic"
	"time"
)

const (
	// gapPause: this long without frames is the host stopping its stream, a
	// pause and not a gap. A run of dropped USB packets is milliseconds to
	// tens of milliseconds; a host that stops playing stops for seconds.
	gapPause = 500 * time.Millisecond
	// gapMin: the sound must fall behind by more than this before it counts.
	// One USB packet is 1 ms; the lag's minimum over a second moves by well
	// under a millisecond without loss.
	gapMin = 2 * time.Millisecond
	// gapDrift: how far the reference may follow the lag upwards in one
	// second of sound without counting it, for a host clock up to 300 ppm
	// slower than the phone's (0.3 ms a second). Downwards it follows freely.
	gapDrift = 300 * time.Microsecond
	// gapGrace: in the first seconds of sound of a flow nothing counts; the
	// reference is taken from the second after them. A host that has just
	// started its stream settles its timing in that time (the trial counted
	// gaps each time a test tool opened the device); a loss within it goes
	// unseen.
	gapGrace = 3 // seconds of sound
)

// monoEpoch anchors the meter's times on the monotonic clock.
var monoEpoch = time.Now()

func mono(t time.Time) int64 { return int64(t.Sub(monoEpoch)) }

// gapMeter finds sound from the USB host that fell behind and never caught
// up. The ring's counters do not see it: those frames never reach the daemon.
//
// While sound flows, each read that delivers frames compares the clock with
// the sound received: lag = time since the flow started - sound received
// since then. A late read that the kernel's buffer makes up (followed by
// quick ones) leaves the smallest lag of each second of sound unchanged.
// Sound that never arrives raises it for good. Once a second of sound, the
// minimum is compared with a reference: more than gapMin above it counts as
// a gap of that size, and the reference moves up to it; otherwise the
// reference follows the minimum down at once and up by at most gapDrift, so
// that small losses add up until they count, and a slow clock difference
// does not.
//
// What it cannot tell apart: a lasting rise in how late the phone wakes the
// capture thread (an idle phone in deep sleep states, for example) looks the
// same as lost sound, and counts once.
//
// It also keeps the largest lateness of each second (lag above the
// reference) for the last minute: how late sound arrived, lost or not.
//
// It runs on the capture goroutine only: one clock read per period, no lock,
// no allocation; results go out through atomics, and the log line is written
// by logGaps on another goroutine.
type gapMeter struct {
	start, last time.Time
	seconds     int   // seconds of sound in this flow
	frames      int64 // received since start
	window      int   // frames in the current second
	least, base time.Duration
	haveBase    bool

	count   atomic.Uint64 // gaps since the daemon started
	lostUS  atomic.Uint64 // their total size
	lastAt  atomic.Int64  // when the last one was found, monotonic nanoseconds
	lastUS  atomic.Int64  // its size
	recent  [8]atomic.Int64
	next    atomic.Uint32
	late    [60]atomic.Int64 // largest lateness in µs per second, by second
	lateSec [60]atomic.Int64 // which second each slot holds
	notify  chan struct{}    // a gap was found; nil in tests
}

// reset starts over: a new source, an overrun or an idle card. Frames the
// daemon itself lost are not the host's gaps.
func (g *gapMeter) reset() { g.start = time.Time{} }

// delivered takes a read of n frames at now.
func (g *gapMeter) delivered(now time.Time, n, rate int) {
	if g.start.IsZero() || now.Sub(g.last) >= gapPause {
		g.start, g.frames, g.window, g.least, g.haveBase = now, 0, 0, math.MaxInt64, false
		g.seconds = 0
	}
	g.last = now
	g.frames += int64(n)
	if g.frames >= int64(rate)*3600 {
		// Keep the arithmetic small on long streams; the lag is unchanged.
		g.start = g.start.Add(time.Duration(g.frames) * time.Second / time.Duration(rate))
		g.frames = 0
	}
	lag := now.Sub(g.start) - time.Duration(g.frames)*time.Second/time.Duration(rate)
	g.least = min(g.least, lag)
	if g.haveBase {
		g.lateness(now, lag-g.base)
	}
	if g.window += n; g.window < rate {
		return
	}
	g.seconds++
	switch rise := g.least - g.base; {
	case !g.haveBase || g.seconds <= gapGrace+1:
		g.base, g.haveBase = g.least, true
	case rise > gapMin:
		g.found(now, rise)
		g.base = g.least
	default:
		g.base = min(g.least, g.base+gapDrift)
	}
	g.least, g.window = math.MaxInt64, 0
}

func (g *gapMeter) lateness(now time.Time, late time.Duration) {
	sec := mono(now) / int64(time.Second)
	i := (sec%int64(len(g.late)) + int64(len(g.late))) % int64(len(g.late)) // a test clock can be before monoEpoch
	slot := &g.late[i]
	if g.lateSec[i].Swap(sec) != sec {
		slot.Store(0)
	}
	if us := int64(late / time.Microsecond); us > slot.Load() {
		slot.Store(us)
	}
}

func (g *gapMeter) found(now time.Time, size time.Duration) {
	g.count.Add(1)
	g.lostUS.Add(uint64(size / time.Microsecond))
	g.lastAt.Store(mono(now))
	g.lastUS.Store(int64(size / time.Microsecond))
	g.recent[g.next.Add(1)%uint32(len(g.recent))].Store(mono(now))
	select {
	case g.notify <- struct{}{}:
	default:
	}
}

// lastMinute counts the gaps found in the minute before now, up to eight.
func (g *gapMeter) lastMinute(now time.Time) int {
	n := 0
	for i := range g.recent {
		if at := g.recent[i].Load(); at != 0 && mono(now)-at < int64(time.Minute) {
			n++
		}
	}
	return n
}

// maxLateness is the largest lateness in the minute before now.
func (g *gapMeter) maxLateness(now time.Time) time.Duration {
	sec := mono(now) / int64(time.Second)
	var most int64
	for i := range g.late {
		if s := g.lateSec[i].Load(); sec-s < int64(len(g.late)) {
			most = max(most, g.late[i].Load())
		}
	}
	return time.Duration(most) * time.Microsecond
}

// logGaps writes the gap log line off the capture thread, at most once a
// second (a gap is found at most once a second of sound).
func logGaps(ctx context.Context, g *gapMeter) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-g.notify:
			log.Printf("input gap: the sound fell about %d ms behind and did not catch up (lost sound, or a lasting rise in read latency)", g.lastUS.Load()/1000)
		}
	}
}
