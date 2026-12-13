package main

import "time"

// The writer keeps its stream on real time: the frames a client has
// received since it attached, sound and silence together, equal the real
// time that has passed, within one chunk, except while the writer waits for
// late sound (up to the wait), after which the count is exact again.
const (
	// settleTime lets a burst of late sound land in the ring before the
	// writer decides how much of it silence has already replaced.
	settleTime = time.Millisecond
	// lateMargin: sound that would put the stream more than a period and
	// this far ahead of real time is late sound and dropped, oldest first.
	lateMargin = time.Millisecond
	// The reference follows a clock difference between host and phone of
	// up to 1500 ppm: driftStep in each driftWindow of continuous sound,
	// so that 1000 ppm is followed with room to spare.
	driftWindow = 500 * time.Millisecond
	driftStep   = 750 * time.Microsecond
	// catchUpLimit: a writer held up longer than this does not send the
	// missed time as silence, which would be a burst at real-time priority
	// and a flood the socket drops; it counts again from now and reports
	// the time skipped. Normal catch-ups are the wait and a ring gap, both
	// well under it.
	catchUpLimit = 200 * time.Millisecond
)

// streamClock counts what the writer has sent against real time.
type streamClock struct {
	rate   int
	origin time.Time // real time at which the frames counted in sent begin
	sent   int       // output frames sent since origin, under a second's worth

	// skew follows a clock difference between host and phone while sound
	// flows, so that it never makes the writer pad or drop in the middle of
	// continuous sound. It stays across pauses and stalls: the stream keeps
	// to the host's clock, without a step when the sound comes back.
	skew   time.Duration
	window time.Time     // start of the window the follower is looking at
	most   time.Duration // the largest lead after sound went out in it
	level  time.Duration // most of the last whole window: the on-time lead
	known  bool          // level has been measured
	onAt   time.Time     // when sound last went out on time
}

func newStreamClock(start time.Time, rate int) *streamClock {
	return &streamClock{rate: rate, origin: start}
}

// add counts frames sent. Whole seconds move into origin, so that the count
// stays small on streams of any length.
func (c *streamClock) add(frames int) {
	c.sent += frames
	for c.sent >= c.rate {
		c.sent -= c.rate
		c.origin = c.origin.Add(time.Second)
	}
}

// end is where the stream sent so far ends, on the real-time clock.
func (c *streamClock) end() time.Time { return c.origin.Add(duration(c.sent, c.rate)) }

// lead is how far the stream runs ahead of real time (negative: behind),
// against the reference that follows the host's clock.
func (c *streamClock) lead(now time.Time) time.Duration { return c.end().Sub(now) - c.skew }

// when is the moment the lead will have fallen to -behind.
func (c *streamClock) when(behind time.Duration) time.Time { return c.end().Add(behind - c.skew) }

// follow notes the lead just after sound went out. Every driftWindow it moves
// the reference by at most driftStep, so that the on-time lead (the largest;
// a late delivery only lowers it) stays between 0 and one period.
func (c *streamClock) follow(now time.Time, lead, period time.Duration) {
	if c.window.IsZero() {
		c.window, c.most = now, lead
		return
	}
	c.most = max(c.most, lead)
	if now.Sub(c.window) < driftWindow {
		return
	}
	c.level, c.known = c.most, true
	switch {
	case c.most > period:
		c.skew += min(c.most-period, driftStep)
		c.level -= min(c.most-period, driftStep)
	case c.most < 0:
		c.skew -= min(-c.most, driftStep)
		c.level += min(-c.most, driftStep)
	}
	c.window = time.Time{}
}

// mark notes sound that went out: on time if it reached the on-time lead.
func (c *streamClock) mark(now time.Time, lead, period time.Duration) {
	if !c.known || lead >= c.onTime(period)-lateMargin {
		c.onAt = now
	}
}

// due is where sound that continues the stream should leave it now: the
// on-time lead, less how far into the next period the source's clock is
// (on-time sound comes a period at a time, at the end of each).
func (c *streamClock) due(now time.Time, period time.Duration) time.Duration {
	at := c.onTime(period)
	if !c.onAt.IsZero() && period > 0 {
		at -= now.Sub(c.onAt) % period
	}
	return at
}

// onTime is the lead on-time sound has had lately, between 0 and a period:
// where sound that continues the stream puts it.
func (c *streamClock) onTime(period time.Duration) time.Duration {
	if !c.known {
		return 0
	}
	return min(max(c.level, 0), period)
}

// reset counts again from t, on the phone's clock: the stream sent so far
// is taken to end there.
func (c *streamClock) reset(t time.Time) {
	c.origin, c.sent, c.skew, c.known, c.onAt = t, 0, 0, false, time.Time{}
	c.restart()
}

// restart starts the follower's window over: padding is no sound to learn
// the host's clock from.
func (c *streamClock) restart() { c.window = time.Time{} }

// framesIn is d of sound at rate, rounded to the nearest frame.
func framesIn(d time.Duration, rate int) int {
	return int((d*time.Duration(rate) + time.Second/2) / time.Second)
}
