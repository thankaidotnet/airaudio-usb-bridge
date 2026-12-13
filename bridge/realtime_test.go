package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// A scripted source on the test clock. Periods of 240 frames are made every
// 5 ms; each frame carries its period's number (never 0), so that silence
// and dropped sound show in the output. During a pause nothing is made.
// During a stall the periods made arrive late, together, 1 µs after its end,
// except those made more than the queue after it began, which are lost, as
// USB packets are when the requests run out. With groups, the late sound
// comes in that many pieces spread over spread instead. After a pause with
// burst, the first burst periods of the new sound arrive together.
type event struct {
	at, length time.Duration
	pause      bool
	groups     int
	spread     time.Duration
	burst      int
	oneFirst   bool // two steps: the first late period, then the rest after spread
}

type arrival struct {
	at   time.Duration
	id   int
	made time.Duration // when the period was complete on the phone's clock; 0: at
}

func script(total time.Duration, events []event, queue time.Duration) (plan []arrival, lost int) {
	return scriptAt(total, events, queue, 0)
}

// scriptAt runs the source's clock ppm fast (negative: slow) against the
// phone's: everything made at m arrives at m/(1+ppm/1e6), events included.
func scriptAt(total time.Duration, events []event, queue time.Duration, ppm float64) (plan []arrival, lost int) {
	id := 0
	for made := period; made <= total; made += period {
		at := made
		skip := false
		for _, e := range events {
			if e.pause && e.burst > 0 && made > e.at+e.length && made <= e.at+e.length+time.Duration(e.burst)*period {
				at = e.at + e.length + time.Duration(e.burst)*period + time.Microsecond
			}
			if made <= e.at || made > e.at+e.length {
				continue
			}
			switch {
			case e.pause:
				skip = true
			case made > e.at+queue:
				skip = true
				lost++
				id++
			case e.oneFirst:
				at = e.at + e.length + time.Microsecond
				if made > e.at+period {
					at += e.spread
				}
			case e.groups > 1:
				g := int(made-e.at-1) * e.groups / int(min(e.length, queue))
				at = e.at + e.length + time.Duration(g)*e.spread/time.Duration(e.groups-1) + time.Microsecond
			default:
				at = e.at + e.length + time.Microsecond
			}
		}
		if !skip {
			id++
			plan = append(plan, arrival{time.Duration(float64(at) / (1 + ppm/1e6)), id, time.Duration(float64(made) / (1 + ppm/1e6))})
		}
	}
	return plan, lost
}

type scriptSource struct {
	start time.Time
	plan  []arrival
	next  int
}

func (s *scriptSource) Format() format         { return format{rate: 48000, period: 240, periods: 16} }
func (s *scriptSource) Close() error           { return nil }
func (s *scriptSource) horizon() time.Duration { return 64 * time.Millisecond } // a gadget card's queue
func (s *scriptSource) label() sourceLabel     { return sourceLabel{kind: "test"} }
func (s *scriptSource) ReadFrames(dst []frame) (int, error) {
	if s.next == len(s.plan) {
		return 0, io.EOF
	}
	a := s.plan[s.next]
	s.next++
	time.Sleep(time.Until(s.start.Add(a.at)))
	for i := range dst {
		dst[i] = frame{mark(a.id), mark(a.id)}
	}
	return len(dst), nil
}

// mark is the sample value a period carries: never 0, and the same again
// only 150 s later.
func mark(id int) int16 { return int16(id%30000 + 1) }

type realtimeRun struct {
	padding, sound, made, lost int // frames
	stalls, drops              uint64
	late                       time.Duration // sound that arrived after it was made
	dropped, drift             time.Duration
	least, most, net           time.Duration // the stream against real time
	padded                     time.Duration // as the writer reported it
}

func (r realtimeRun) String() string {
	return fmt.Sprintf("padding %s, dropped %v, lost %s, net %v", ms(r.padding), r.dropped, ms(r.lost), r.net)
}

func ms(frames int) string { return fmt.Sprintf("%v", time.Duration(frames)*time.Second/48000) }

// runRealtime streams the script through the real capture loop and writer
// at 48 kHz. The client attaches at attach (the script starts 10 µs before
// the writer's first chunk boundary, so that nothing ties on the test clock)
// and reads until the last period's last frame. After every chunk the
// stream's length is compared with the real time since the client attached.
func runRealtime(t *testing.T, total time.Duration, events []event, attach time.Duration) realtimeRun {
	return runRealtimeAt(t, total, events, attach, 0)
}

// runRealtimeAt is runRealtime with the source's clock ppm off the phone's.
// The stream is compared with the writer's reference, which follows the
// host's clock: the client's count less the drift the status reports.
func runRealtimeAt(t *testing.T, total time.Duration, events []event, attach time.Duration, ppm float64) realtimeRun {
	plan, lost := scriptAt(total, events, 64*time.Millisecond, ppm)
	return runPlanLost(t, plan, lost, attach, 0)
}

func runPlan(t *testing.T, plan []arrival, attach time.Duration) realtimeRun {
	return runPlanLost(t, plan, 0, attach, 0)
}

// runPlanLost: behind lets the stream end up to that far behind the
// reference (a host slower than the follower keeps up with).
func runPlanLost(t *testing.T, plan []arrival, lost int, attach, behind time.Duration) realtimeRun {
	var run realtimeRun
	run.lost = lost * 240
	var arrived time.Duration // the source delivers in order
	for _, a := range plan {
		arrived = max(arrived, a.at)
		if a.made != 0 && arrived > a.made+time.Microsecond {
			run.late += period
		}
	}
	run.made = (len(plan) + lost) * 240
	last := mark(plan[len(plan)-1].id)
	synctest.Test(t, func(t *testing.T) {
		r := newRing(48000 / 2) // 500 ms: only the writer's choices count here
		src := &scriptSource{start: time.Now(), plan: plan}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		if realtimeWithTap {
			defer tapRing(r)()
		}
		captured := make(chan struct{})
		go func() {
			defer close(captured)
			capture(ctx, r, func() (source, error) { return src, nil }, false, 0)
		}()
		time.Sleep(attach + 10*time.Microsecond)
		origin := time.Now()
		received, ofLast := 0, 0
		run.least, run.most = time.Hour, -time.Hour
		lead := func() time.Duration {
			return time.Duration(received)*time.Second/48000 - time.Since(origin) - time.Duration(r.driftNS.Load())
		}
		w := chunkWriter{try: func(b []byte) (int, error) {
			before := lead() // what the status says now: this chunk is not yet counted
			run.least = min(run.least, before)
			for data := b[bytes.IndexByte(b, '\n')+1 : len(b)-2]; len(data) >= frameBytes; data = data[frameBytes:] {
				received++
				switch v := int16(binary.LittleEndian.Uint16(data)); {
				case v == 0:
					run.padding++
				default:
					run.sound++
					if v == last {
						ofLast++
					} else {
						ofLast = 0
					}
				}
			}
			run.most = max(run.most, lead())
			if ofLast == 240 && time.Since(src.start) >= plan[len(plan)-1].at {
				run.net = lead()
				if gauge := time.Duration(r.streamEnd.Load() - mono(time.Now())); gauge != before {
					t.Errorf("status gauge %v, stream %v", gauge, before)
				}
				return 0, io.EOF
			}
			return len(b), nil
		}}
		h := endpoint{ring: r, rate: 48000}
		r.attach()
		h.streamFrom(r.take, ctx.Done(), 48000, (*filter)(nil).stream(), nil, &w)
		cancel()
		<-captured
		st := r.snapshot()
		run.dropped, run.padded, run.stalls, run.drops = st.lateDropped, st.padded, st.paddedStalls, st.lateDrops
		run.drift = time.Duration(r.driftNS.Load())
	})
	wait := 40 * time.Millisecond
	chunk := 5 * time.Millisecond
	if run.least < -(wait+chunk) || run.most > chunk+lateMargin {
		t.Errorf("stream went from %v to %v against real time", run.least, run.most)
	}
	// On-time sound keeps the lead between 0 and a period, plus what the
	// follower has not yet taken up.
	if run.net < -chunk-behind || run.net > chunk+lateMargin {
		t.Errorf("ended %v from real time", run.net)
	}
	if run.padded != time.Duration(run.padding)*time.Second/48000 {
		t.Errorf("writer reported %v of padding, sent %s", run.padded, ms(run.padding))
	}
	if gone := time.Duration(run.made-run.lost-run.sound) * time.Second / 48000; attach == 0 && (gone-run.dropped < 0 || gone-run.dropped > time.Duration(run.drops)*time.Microsecond) {
		t.Errorf("writer reported %v of late sound dropped, %v did not arrive", run.dropped, gone)
	}
	return run
}

func roundMS(d time.Duration) int { return int((d + time.Millisecond/2) / time.Millisecond) }

// One stall or pause at 1 s in two seconds of sound, wait 40 ms, queue 64 ms.
// The table is in README.md.
func TestRealtimeEvents(t *testing.T) {
	quietLog(t)
	var table strings.Builder
	fmt.Fprintf(&table, "%-36s %9s %9s %9s %9s\n", "case", "padding", "dropped", "lost", "net")
	for _, tc := range []struct {
		name                   string
		e                      event
		padding, dropped, lost int // ms; -1: either way (see below)
	}{
		// The late sound is dropped as far as it would put the stream ahead
		// of where on-time sound would leave it at that moment.
		{"stall 10 ms", event{at: time.Second, length: 10 * time.Millisecond}, 0, 0, 0},
		{"stall 30 ms", event{at: time.Second, length: 30 * time.Millisecond}, 0, 0, 0},
		{"stall 39 ms", event{at: time.Second, length: 39 * time.Millisecond}, 0, 0, 0},
		{"stall 41 ms", event{at: time.Second, length: 41 * time.Millisecond}, 40, 40, 0},
		{"stall 60 ms", event{at: time.Second, length: 60 * time.Millisecond}, 55, 55, 0},
		{"stall 100 ms (queue 64 ms)", event{at: time.Second, length: 100 * time.Millisecond}, 95, 55, 40},
		// The burst lands at the very moment the writer pads: whichever goes
		// first, the stream ends on real time.
		{"burst exactly as padding starts", event{at: time.Second, length: 40*time.Millisecond + 9*time.Microsecond}, -1, -1, 0},
		// A pause shorter than the wait: the sound that comes back is held
		// until the wait is over, then gets the gap's silence in front.
		{"pause 10 ms", event{at: time.Second, length: 10 * time.Millisecond, pause: true}, 10, 0, 0},
		{"pause 30 ms", event{at: time.Second, length: 30 * time.Millisecond, pause: true}, 30, 0, 0},
		{"pause 0.1 s", event{at: time.Second, length: 100 * time.Millisecond, pause: true}, 100, 0, 0},
		{"pause 0.5 s", event{at: time.Second, length: 500 * time.Millisecond, pause: true}, 500, 0, 0},
		{"pause 3 s", event{at: time.Second, length: 3 * time.Second, pause: true}, 3000, 0, 0},
		{"pause 30 s", event{at: time.Second, length: 30 * time.Second, pause: true}, 30000, 0, 0},
	} {
		total := 2*time.Second + tc.e.length
		if !tc.e.pause {
			total = 2 * time.Second
		}
		r := runRealtime(t, total, []event{tc.e}, 0)
		fmt.Fprintf(&table, "%-36s %9s %9v %9s %9v\n", tc.name, ms(r.padding), r.dropped, ms(r.lost), r.net)
		got := [3]int{r.padding / 48, roundMS(r.dropped), r.lost / 48}
		if tc.padding < 0 {
			if got[0]-got[1] < 0 || got[0]-got[1] > 2 {
				t.Errorf("%s: padding %d ms, dropped %d ms", tc.name, got[0], got[1])
			}
		} else if want := [3]int{tc.padding, tc.dropped, tc.lost}; got != want {
			t.Errorf("%s: padding, dropped, lost %v ms, want %v", tc.name, got, want)
		}
		// One stall counted for each event that padded, none for one bridged.
		if want := uint64(min(1, r.padding)); r.stalls != want {
			t.Errorf("%s: %d stalls counted, want %d", tc.name, r.stalls, want)
		}
	}
	t.Logf("wait 40 ms, queue 64 ms:\n%s", table.String())
}

// Ten minutes of sound with a stall every few seconds and a pause every half
// minute: within the wait and a chunk of real time throughout, and within a
// chunk at the end.
func TestRealtimeTenMinutes(t *testing.T) {
	quietLog(t)
	var events []event
	stalls := []time.Duration{10, 30, 39, 41, 60, 100}
	pauses := []time.Duration{100, 500, 3000}
	next := 30 * time.Second
	for i, at := 0, 3*time.Second; at < 10*time.Minute-10*time.Second; i++ {
		if at >= next {
			events = append(events, event{at: at, length: pauses[i%len(pauses)] * time.Millisecond, pause: true})
			at += pauses[i%len(pauses)]*time.Millisecond + 2*time.Second
			next += 30 * time.Second
			continue
		}
		events = append(events, event{at: at, length: stalls[i%len(stalls)] * time.Millisecond})
		at += time.Duration(3+i%5) * time.Second
	}
	r := runRealtime(t, 10*time.Minute, events, 0)
	t.Logf("%d events: %v; from %v to %v against real time", len(events), r, r.least, r.most)
}

// A client that attaches during a pause and one that attaches during a stall.
func TestRealtimeAttachDuringEvent(t *testing.T) {
	quietLog(t)
	pause := runRealtime(t, 5*time.Second, []event{{at: time.Second, length: 2 * time.Second, pause: true}}, 2*time.Second+2500*time.Microsecond)
	stall := runRealtime(t, 2*time.Second, []event{{at: time.Second, length: 60 * time.Millisecond}}, time.Second+22500*time.Microsecond)
	t.Logf("attached during a pause: %v; during a stall: %v", pause, stall)
	if stall.dropped == 0 {
		t.Error("attached during a stall: the late sound from before the client came was not dropped")
	}
}

// A host clock 200 ppm fast or slow over two minutes of continuous sound:
// the reference follows it, so the writer neither pads nor drops.
func TestRealtimeClockDrift(t *testing.T) {
	quietLog(t)
	for _, ppm := range []float64{200, -200} {
		var plan []arrival
		for i := 1; i <= 24000; i++ {
			plan = append(plan, arrival{at: time.Duration(float64(time.Duration(i)*period) / (1 + ppm/1e6)), id: i})
		}
		synctest.Test(t, func(t *testing.T) {
			r := newRing(48000 / 2)
			src := &scriptSource{start: time.Now(), plan: plan}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go capture(ctx, r, func() (source, error) { return src, nil }, false, 0)
			time.Sleep(10 * time.Microsecond)
			sound, zeros := 0, 0
			w := chunkWriter{try: func(b []byte) (int, error) {
				for data := b[bytes.IndexByte(b, '\n')+1 : len(b)-2]; len(data) >= frameBytes; data = data[frameBytes:] {
					if binary.LittleEndian.Uint16(data) == 0 {
						zeros++
					} else {
						sound++
					}
				}
				if sound == len(plan)*240 {
					return 0, io.EOF
				}
				return len(b), nil
			}}
			h := endpoint{ring: r, rate: 48000}
			r.attach()
			h.streamFrom(r.take, ctx.Done(), 48000, (*filter)(nil).stream(), nil, &w)
			if st := r.snapshot(); zeros != 0 || st.lateDrops != 0 || sound != len(plan)*240 {
				t.Errorf("%+.0f ppm: %d frames of padding, %v dropped, %d of %d sound frames", ppm, zeros, st.lateDropped, sound, len(plan)*240)
			}
		})
	}
}

// 5.1 across a pause, at both rates: the stream equals the sound with the
// pause's silence in its place, run through fresh filters in one go. The
// catch-up silence goes through the resampler, the filters and the rear
// delay like sound, so the writer adds no step of its own.
func TestRealtimeSurroundPause(t *testing.T) {
	quietLog(t)
	plan, _ := script(time.Second+300*time.Millisecond, []event{{at: 500 * time.Millisecond, length: 100 * time.Millisecond, pause: true}}, 0)
	periodOf := func(id int) []frame {
		f := make([]frame, 240)
		for i := range f {
			v := int16(12000 * math.Sin(2*math.Pi*440*float64(id*240+i)/48000))
			f[i] = frame{v, v / 3}
		}
		return f
	}
	for _, rate := range []int{44100, 48000} {
		var payload []byte
		var before int // padding takes before the sound came back
		synctest.Test(t, func(t *testing.T) {
			r := newRing(48000 / 2)
			src := &sineSource{scriptSource{start: time.Now(), plan: plan}, periodOf}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go capture(ctx, r, func() (source, error) { return src, nil }, false, 0)
			time.Sleep(10 * time.Microsecond)
			back := uint64(100 * 240) // frames before the pause
			w := chunkWriter{try: func(b []byte) (int, error) {
				payload = append(payload, b[bytes.IndexByte(b, '\n')+1:len(b)-2]...)
				if st := r.snapshot(); before == 0 && st.out > back {
					before = int((st.padded + 2500*time.Microsecond) / (5 * time.Millisecond))
				}
				if r.snapshot().out == uint64(len(plan)*240) {
					return 0, io.EOF
				}
				return len(b), nil
			}}
			var f *filter
			if rate != 48000 {
				f = newFilter(48000, rate)
			}
			h := endpoint{ring: r, rate: 48000}
			r.attach()
			h.streamFrom(r.take, ctx.Done(), rate, f.stream(), newUpmix(rate, surround), &w)
		})
		var input []frame
		for _, a := range plan {
			if a.id == 101 {
				input = append(input, make([]frame, before*240)...)
			}
			input = append(input, periodOf(a.id)...)
		}
		var f *filter
		if rate != 48000 {
			f = newFilter(48000, rate)
		}
		res, up := f.stream(), newUpmix(rate, surround)
		var want []byte
		for len(input) > 0 {
			k := min(240, len(input))
			for _, p := range up.process(res.process(input[:k], nil), nil) {
				want = binary.LittleEndian.AppendUint16(want, uint16(p[0]))
				want = binary.LittleEndian.AppendUint16(want, uint16(p[1]))
			}
			input = input[k:]
		}
		n := min(len(payload), len(want))
		if before != 20 || n < len(want)-12*240 || !bytes.Equal(payload[:n], want[:n]) {
			i := 0
			for i < n && payload[i] == want[i] {
				i++
			}
			t.Errorf("%d Hz: %d padding takes, %d of %d bytes, first difference at byte %d", rate, before, n, len(want), i)
		}
	}
}

type sineSource struct {
	scriptSource
	periodOf func(int) []frame
}

func (s *sineSource) ReadFrames(dst []frame) (int, error) {
	if s.next == len(s.plan) {
		return 0, io.EOF
	}
	id := s.plan[s.next].id
	n, err := s.scriptSource.ReadFrames(dst)
	copy(dst, s.periodOf(id))
	return n, err
}

// A writer held up for 5 s does not send 5 s of silence at once: it counts
// again from the sound in hand and reports the time skipped, with sound
// flowing (the ring overflows) and during a pause. Held up 150 ms, under
// the bound of 200 ms, it sends the missed time at once and skips nothing.
func TestRealtimeLongHoldUp(t *testing.T) {
	quietLog(t)
	for _, tc := range []struct {
		flowing           bool
		hold, least, most time.Duration // the hold-up; the time skipped, from and to
	}{
		{true, 5 * time.Second, 4900 * time.Millisecond, 5*time.Second + 10*time.Millisecond},
		{false, 5 * time.Second, 4900 * time.Millisecond, 5*time.Second + 10*time.Millisecond},
		{true, 150 * time.Millisecond, 0, 0},
		{false, 150 * time.Millisecond, 0, 0},
	} {
		flowing := tc.flowing
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			r := newRing(8 * 240)
			putting := make(chan struct{})
			go func() {
				defer close(putting)
				buf := make([]frame, 240)
				for id := 1; flowing; id++ {
					for i := range buf {
						buf[i] = frame{mark(id), mark(id)}
					}
					r.put(buf)
					select {
					case <-ctx.Done():
						return
					case <-time.After(period):
					}
				}
			}()
			defer func() { <-putting }()
			start := time.Now()
			held := false
			take := func(dst []frame) (int, uint64) {
				if !held && time.Since(start) >= time.Second {
					held = true
					time.Sleep(tc.hold)
				}
				return r.take(dst)
			}
			var zeros, burst, most int
			var lastAt time.Time
			w := chunkWriter{try: func(b []byte) (int, error) {
				if !time.Now().Equal(lastAt) {
					burst, lastAt = 0, time.Now()
				}
				for data := b[bytes.IndexByte(b, '\n')+1 : len(b)-2]; len(data) >= frameBytes; data = data[frameBytes:] {
					burst++
					if binary.LittleEndian.Uint32(data) == 0 {
						zeros++
					}
				}
				most = max(most, burst)
				return len(b), nil
			}}
			h := endpoint{ring: r, rate: 48000}
			r.attach()
			h.streamFrom(take, ctx.Done(), 48000, (*filter)(nil).stream(), nil, &w)
			skipped := r.snapshot().skipped
			if skipped < tc.least || skipped > tc.most || most > 48000/5 {
				t.Errorf("sound flowing %t, held up %v: skipped %v, most sent at one moment %s", flowing, tc.hold, skipped, ms(most))
			}
		})
	}
}

// The reference follows the host's clock up to 1000 ppm. Five minutes of
// continuous sound from a host 50, 300 or 1000 ppm fast or slow: nothing is
// padded or dropped (a follower with the wrong sign, or one tracking the
// smallest lead, would pad or drop here).
func TestRealtimeDriftFollowed(t *testing.T) {
	quietLog(t)
	for _, ppm := range []float64{50, -50, 300, -300, 1000, -1000} {
		r := runRealtimeAt(t, 5*time.Minute, nil, 0, ppm)
		if r.padding != 0 || r.dropped != 0 {
			t.Errorf("%+.0f ppm: %s", ppm, r)
		}
	}
}

// Beyond 1500 ppm the follower keeps up only to 1500 ppm, and the stream is
// held within a period ahead and the wait behind of the reference: a fast
// host loses the excess as late sound, a slow one gets it as padding. (A
// follower without its step limit would keep up and drop nothing.)
func TestRealtimeDriftBeyondRange(t *testing.T) {
	quietLog(t)
	for _, ppm := range []float64{3000, -3000} {
		plan, _ := scriptAt(2*time.Minute, nil, 0, ppm)
		r := runPlanLost(t, plan, 0, 0, 40*time.Millisecond)
		excess := time.Duration((math.Abs(ppm) - 1500) * 120 * 1000) // ns over two minutes
		got := r.dropped
		if ppm < 0 {
			got = time.Duration(r.padding) * time.Second / 48000
		}
		if got < excess*8/10 || got > excess*16/10 {
			t.Errorf("%+.0f ppm: %s; want about %v taken up", ppm, r, excess)
		}
	}
}

// A source whose every seventh period comes 3 ms late: the follower takes
// the on-time deliveries as its level, so a 41 ms stall still pads at the
// wait as it does without the jitter (one tracking the smallest lead would
// move the level by the jitter and bridge it instead).
func TestRealtimeDriftJitter(t *testing.T) {
	quietLog(t)
	plan, _ := script(70*time.Second, []event{{at: 65 * time.Second, length: 41 * time.Millisecond}}, 64*time.Millisecond)
	for i := range plan {
		if plan[i].id%7 == 0 && plan[i].at < 65*time.Second {
			plan[i].at += 3 * time.Millisecond
		}
	}
	r := runPlan(t, plan, 0)
	if got := [2]int{r.padding / 48, roundMS(r.dropped)}; got != [2]int{40, 40} {
		t.Errorf("41 ms stall after jitter: padding and dropped %v ms, want [40 40]", got)
	}
}

// Drift for five minutes, then a pause or a stall: nothing is dropped that
// was not late. (The run with the drift at an hour is TestRealtimeDriftHour.)
func TestRealtimeDriftThenEvent(t *testing.T) {
	quietLog(t)
	driftThenEvent(t, 5*time.Minute)
}

// The same after an hour of drift; it takes minutes, so it runs only with
// PCM_BRIDGE_LONG=1.
func TestRealtimeDriftHour(t *testing.T) {
	if os.Getenv("PCM_BRIDGE_LONG") == "" {
		t.Skip("set PCM_BRIDGE_LONG=1: an hour of drift before each event")
	}
	quietLog(t)
	driftThenEvent(t, time.Hour)
}

func driftThenEvent(t *testing.T, before time.Duration) {
	var table strings.Builder
	for _, ppm := range []float64{50, -50, 300, -300, 1000, -1000} {
		for _, e := range []event{
			{at: before, length: 60 * time.Millisecond, pause: true}, {at: before, length: 100 * time.Millisecond, pause: true},
			{at: before, length: time.Second, pause: true}, {at: before, length: 41 * time.Millisecond}, {at: before, length: 64 * time.Millisecond},
			{at: before, length: 60 * time.Millisecond, groups: 4, spread: 30 * time.Millisecond},
		} {
			total := before + e.length + 2*time.Second
			r := runRealtimeAt(t, total, []event{e}, 0, ppm)
			late := r.late
			fmt.Fprintf(&table, "%+5.0f ppm, %-5v %-5v padding %-8s dropped %-8v drift %v\n", ppm, e.length, map[bool]string{true: "pause", false: "stall"}[e.pause], ms(r.padding), r.dropped, r.drift)
			if r.dropped > late+200*time.Microsecond {
				t.Errorf("%+.0f ppm, then a %v %s: %v dropped, only %v was late", ppm, e.length, map[bool]string{true: "pause", false: "stall"}[e.pause], r.dropped, late)
			}
		}
	}
	t.Logf("after %v of drift:\n%s", before, table.String())
}

// Late sound that trickles in after padding began, in four pieces over 30
// or 100 ms: each piece is dropped as far as it would put the stream ahead,
// and the stream ends within a period of real time (checked in runRealtime).
func TestRealtimeTrickle(t *testing.T) {
	quietLog(t)
	for _, spread := range []time.Duration{30 * time.Millisecond, 100 * time.Millisecond} {
		r := runRealtime(t, 2*time.Second, []event{{at: time.Second, length: 60 * time.Millisecond, groups: 4, spread: spread}}, 0)
		if r.dropped < 40*time.Millisecond {
			t.Errorf("late sound over %v: %s", spread, r)
		}
	}
}

// After a pause the new sound may come as a burst of several periods at
// once: what would put the stream ahead of real time is dropped, oldest
// first, the newest kept; over many pauses the stream does not grow.
func TestRealtimeResumeBurst(t *testing.T) {
	quietLog(t)
	var events []event
	for i := range 12 {
		events = append(events, event{at: time.Duration(2+2*i) * time.Second, length: 200 * time.Millisecond, pause: true, burst: i + 1})
	}
	r := runRealtime(t, 30*time.Second, events, 0)
	t.Logf("12 pauses, bursts of 1 to 12 periods: %s", r)
	if r.dropped > 12*13/2*period {
		t.Errorf("dropped more than came in bursts: %s", r)
	}
}

// Sound that is only delayed, within the wait, goes out whole however it
// comes: at once, or one period first and the rest later. A real pause as
// short goes out with its silence in front, at the end of the wait.
func TestRealtimeDelayedInSteps(t *testing.T) {
	quietLog(t)
	for _, tc := range []struct {
		name             string
		e                event
		padding, dropped int // ms
	}{
		{"delay 15 ms, at once", event{at: time.Second, length: 15 * time.Millisecond}, 0, 0},
		{"delay 15 ms, two steps 3 ms apart", event{at: time.Second, length: 15 * time.Millisecond, oneFirst: true, spread: 3 * time.Millisecond}, 0, 0},
		{"delay 30 ms, two steps 8 ms apart", event{at: time.Second, length: 30 * time.Millisecond, oneFirst: true, spread: 8 * time.Millisecond}, 0, 0},
		{"two 15 ms delays in steps, 20 ms apart", event{at: time.Second, length: 15 * time.Millisecond, oneFirst: true, spread: 3 * time.Millisecond}, 0, 0},
		{"pause 15 ms", event{at: time.Second, length: 15 * time.Millisecond, pause: true}, 15, 0},
	} {
		events := []event{tc.e}
		if strings.HasPrefix(tc.name, "two ") {
			second := tc.e
			second.at += 20 * time.Millisecond
			events = append(events, second)
		}
		r := runRealtime(t, 2*time.Second, events, 0)
		if got := [2]int{r.padding / 48, roundMS(r.dropped)}; got != [2]int{tc.padding, tc.dropped} {
			t.Errorf("%s: padding and dropped %v ms, want [%d %d]", tc.name, got, tc.padding, tc.dropped)
		}
	}
}

// Late sound is dropped oldest first: of a 60 ms stall's late periods, the
// newest go out, the oldest do not.
func TestRealtimeDropsOldestFirst(t *testing.T) {
	quietLog(t)
	plan, _ := script(2*time.Second, []event{{at: time.Second, length: 60 * time.Millisecond}}, 64*time.Millisecond)
	stall := map[int16]bool{}
	for _, a := range plan {
		if a.at > a.made+time.Microsecond {
			stall[mark(a.id)] = true
		}
	}
	var sent []int16
	synctest.Test(t, func(t *testing.T) {
		r := newRing(48000 / 2)
		src := &scriptSource{start: time.Now(), plan: plan}
		ctx, cancel := context.WithCancel(t.Context())
		captured := make(chan struct{})
		go func() {
			defer close(captured)
			capture(ctx, r, func() (source, error) { return src, nil }, false, 0)
		}()
		defer func() { cancel(); <-captured }()
		time.Sleep(10 * time.Microsecond)
		w := chunkWriter{try: func(b []byte) (int, error) {
			for data := b[bytes.IndexByte(b, '\n')+1 : len(b)-2]; len(data) >= frameBytes; data = data[frameBytes:] {
				if v := int16(binary.LittleEndian.Uint16(data)); stall[v] && !slices.Contains(sent, v) {
					sent = append(sent, v)
				}
			}
			if time.Since(src.start) > 1200*time.Millisecond {
				return 0, io.EOF
			}
			return len(b), nil
		}}
		h := endpoint{ring: r, rate: 48000}
		r.attach()
		h.streamFrom(r.take, ctx.Done(), 48000, (*filter)(nil).stream(), nil, &w)
	})
	newest := int16(0)
	for v := range stall {
		newest = max(newest, v)
	}
	if len(sent) > 1 || len(sent) == 1 && sent[0] != newest {
		t.Errorf("late periods sent %v; at most the newest, %d", sent, newest)
	}
}

// A hold-up inside the padding itself (the socket write blocks for a
// second in the middle of a pause) does not end in a burst of the missed
// second: the bound is checked at every chunk of silence.
func TestRealtimeHoldUpWhilePadding(t *testing.T) {
	quietLog(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()
		r := newRing(4800)
		held := false
		var burst, most int
		var lastAt time.Time
		w := chunkWriter{try: func(b []byte) (int, error) {
			if !held && time.Since(lastAt) < time.Hour && lastAt.Sub(time.Time{}) > 0 && time.Now().After(lastAt) && r.snapshot().padded > 100*time.Millisecond {
				held = true
				time.Sleep(time.Second)
			}
			if !time.Now().Equal(lastAt) {
				burst, lastAt = 0, time.Now()
			}
			burst += (len(b) - bytes.IndexByte(b, '\n') - 3) / frameBytes
			most = max(most, burst)
			return len(b), nil
		}}
		h := endpoint{ring: r, rate: 48000}
		r.attach()
		h.streamFrom(r.take, ctx.Done(), 48000, (*filter)(nil).stream(), nil, &w)
		if !held || most > 48000/5+240 || r.snapshot().skipped < 900*time.Millisecond {
			t.Errorf("held %t: most sent at one moment %s, skipped %v", held, ms(most), r.snapshot().skipped)
		}
	})
}
