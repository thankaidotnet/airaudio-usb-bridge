package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"runtime"
	"sync/atomic"
	"time"
)

// One signed 16-bit stereo frame. File and network boundaries use little endian.
type frame [2]int16

const frameBytes = 4

type format struct {
	rate, period, periods, buffer int
}

type source interface {
	Format() format
	ReadFrames([]frame) (int, error)
	Close() error
}

type openSource func() (source, error)

// What /v1/status says about the open source. Sources may implement labeled.
type sourceLabel struct{ kind, card string }

type labeled interface{ label() sourceLabel }

// lateSource is a source whose sound can arrive up to horizon late and
// still arrive in full: a gadget card, by its queue of USB requests.
type lateSource interface{ horizon() time.Duration }

// defaultWait is how far behind real time the stream may fall for a gadget
// card before the writer pads (-wait).
const defaultWait = 40 * time.Millisecond

// waitFloor is the shortest wait: one period plus 15 ms for scheduling, at
// least 20 ms. Test sources and capture adapters get it.
func waitFloor(period time.Duration) time.Duration {
	return max(minIdle, period+15*time.Millisecond)
}

// waitFor is the wait for a source: for one whose sound can arrive late in
// full (a gadget card), the wait asked for, kept between the floor and what
// its queue can still deliver late; for any other source the floor.
func waitFor(period, horizon, asked time.Duration) time.Duration {
	floor := waitFloor(period)
	if horizon <= 0 {
		return floor
	}
	return min(max(asked, floor), max(floor, horizon))
}

type sourceInfo struct {
	sourceLabel
	format
}

var (
	errOverrun = errors.New("capture overrun")
	errIdle    = errors.New("capture idle")
)

// skipYield is set only by TestPipelineCPU, to measure what the yield saves.
var skipYield atomic.Bool

func duration(frames, rate int) time.Duration {
	return time.Duration(frames) * time.Second / time.Duration(rate)
}

func magnitude(sample int16) int {
	return max(int(sample), -int(sample))
}

type pacedSource struct {
	format
	pattern string
	file    *os.File
	raw     []byte
	index   int64
	due     time.Time
}

func (s *pacedSource) Format() format     { return s.format }
func (s *pacedSource) label() sourceLabel { return sourceLabel{kind: "test"} }
func (s *pacedSource) Close() error {
	if s.file != nil {
		return s.file.Close()
	}
	return nil
}

func (s *pacedSource) ReadFrames(dst []frame) (int, error) {
	var err error
	if s.file != nil {
		var n int
		n, err = io.ReadFull(s.file, s.raw[:len(dst)*frameBytes])
		dst = dst[:n/frameBytes]
		for i := range dst {
			dst[i] = frame{
				int16(binary.LittleEndian.Uint16(s.raw[i*4:])),
				int16(binary.LittleEndian.Uint16(s.raw[i*4+2:])),
			}
		}
		if err == io.ErrUnexpectedEOF && n%frameBytes == 0 {
			err = io.EOF
		}
	} else {
		for i := range dst {
			index := s.index + int64(i)
			dst[i] = frame{}
			half := int64(s.rate / 2)
			if s.pattern == "click" {
				if index%half == 0 {
					dst[i] = frame{28000, 28000}
				}
			} else if index%half < half/2 {
				dst[i][index/half%2] = int16(math.Round(16000 * math.Sin(2*math.Pi*float64(index%int64(s.rate))*1000/float64(s.rate))))
			}
		}
	}
	// Subtract frame deadlines within one second to carry fractional nanoseconds.
	phase := int(s.index % int64(s.rate))
	s.index += int64(len(dst))
	period := duration(phase+len(dst), s.rate) - duration(phase, s.rate)
	s.due = s.due.Add(period)
	// Like a sound card, keep real time across a late read: what fits in the
	// hardware buffer is delivered at once, and only a longer stall loses time.
	if wait := time.Until(s.due); wait > 0 {
		time.Sleep(wait)
	} else if wait < -time.Duration(s.periods)*period {
		s.due = time.Now()
	}
	return len(dst), err
}

func (c config) open() (source, error) {
	if c.kind == "alsa" {
		return openALSA(c)
	}
	s := &pacedSource{format: format{rate: c.rate, period: c.period, periods: c.periods}, pattern: c.pattern, due: time.Now()}
	if c.kind == "file" {
		f, err := os.Open(c.path)
		if err != nil {
			return nil, err
		}
		s.file, s.raw = f, make([]byte, c.period*frameBytes)
	}
	return s, nil
}

func capture(ctx context.Context, b *ring, open openSource, trace bool, threshold int) error {
	var index uint64
	var lastError string
	for ctx.Err() == nil {
		s, err := open()
		if err == nil {
			f := s.Format()
			if err := periodFitsRing(f.period, len(b.data)); err != nil {
				s.Close()
				return err
			}
			// How far behind real time the writer lets the stream fall before
			// it pads. Sound that arrives later than that is dropped as far
			// as silence took its place (http.go).
			var horizon time.Duration
			if l, ok := s.(lateSource); ok {
				horizon = l.horizon()
			}
			p := duration(f.period, f.rate)
			b.periodNS.Store(int64(p))
			b.waitNS.Store(int64(waitFor(p, horizon, b.gadgetWait)))
			b.notify()
			info := &sourceInfo{format: f}
			if l, ok := s.(labeled); ok {
				info.sourceLabel = l.label()
			}
			b.info.Store(info)
			b.meter.reset()
			b.gaps.reset()
			log.Printf("source capturing rate=%d period=%d periods=%d buffer=%d kind=%s card=%q", f.rate, f.period, f.periods, f.buffer, info.kind, info.card)
			lastError = ""
			b.setSource(capturing)
			buf := make([]frame, f.period)
			stalled := 0 // reads in a row that ended in an overrun without frames
			for ctx.Err() == nil {
				var n int
				n, err = s.ReadFrames(buf)
				if n != 0 {
					stalled = 0
					if trace {
						tracePeriod(buf[:n], index, threshold)
					}
					now := time.Now() // the one clock read per period
					b.gaps.delivered(now, n, f.rate)
					b.meter.add(buf[:n], f.rate)
					// Before put, so that the writer put wakes is the one
					// that runs first at the yield below.
					if t := b.monitor.Load(); t != nil {
						t.put(buf[:n])
					}
					b.put(buf[:n])
					index += uint64(n)
					if !skipYield.Load() {
						// put has just made the writer runnable, queued behind
						// this goroutine. Let it run now, on this thread. Left
						// queued while the next read blocks, it makes the Go
						// runtime take this goroutine's processor away to run
						// it: a thread wake in about a third of all periods,
						// and the runtime's monitor thread then polls every
						// 20 us for a while.
						runtime.Gosched()
					}
				}
				if err == errIdle {
					b.gaps.reset()
					continue
				}
				if errors.Is(err, errOverrun) {
					b.overrun()
					b.gaps.reset() // frames lost here are the daemon's, counted as overruns
					// A card that overruns at once on every read would turn
					// this into a busy loop on the real-time thread. Normal
					// overruns are followed by frames and never wait here.
					if stalled++; n == 0 && stalled >= 4 {
						time.Sleep(duration(f.period, f.rate))
					}
					if err == errOverrun {
						continue
					}
				}
				if err != nil {
					break
				}
			}
			s.Close()
			b.info.Store(nil)
			b.setSource(absent)
			if ctx.Err() != nil {
				return nil
			}
			if err == io.EOF {
				log.Print("source ended")
				return nil
			}
		}
		if err != nil && err.Error() != lastError {
			log.Printf("source absent: %v; retry in 500ms", err)
			lastError = err.Error()
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(500 * time.Millisecond):
		}
	}
	return nil
}

func tracePeriod(frames []frame, index uint64, threshold int) {
	stamp, err := traceTime()
	if err != nil {
		log.Printf("trace clock: %v", err)
		return
	}
	for i, f := range frames {
		if max(magnitude(f[0]), magnitude(f[1])) >= threshold {
			log.Printf("trace %s=%d frame=%d period_start=%d period_frames=%d", traceClockName, stamp, index+uint64(i), index, len(frames))
			return
		}
	}
}

func probe(c config, w io.Writer) error {
	s, err := openALSA(c)
	if err != nil {
		return err
	}
	defer s.Close()
	f := s.Format()
	fmt.Fprintf(w, "accepted format=S16_LE channels=2 rate=%d period_frames=%d periods=%d buffer_frames=%d\n", f.rate, f.period, f.periods, f.buffer)
	buf := make([]frame, f.period)
	var peak [2]int
	total, overruns := 0, 0
	for total < f.rate {
		n, err := s.ReadFrames(buf[:min(f.period, f.rate-total)])
		if err == errOverrun {
			overruns++
			continue
		}
		if err == errIdle {
			continue
		}
		if err != nil {
			return err
		}
		for _, sample := range buf[:n] {
			for ch, v := range sample {
				peak[ch] = max(peak[ch], magnitude(v))
			}
		}
		total += n
	}
	fmt.Fprintf(w, "frames=%d peak_left=%d peak_right=%d overruns=%d\n", total, peak[0], peak[1], overruns)
	return nil
}
