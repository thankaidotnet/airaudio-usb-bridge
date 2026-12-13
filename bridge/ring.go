package main

import (
	"sync"
	"sync/atomic"
	"time"
)

const minIdle = 20 * time.Millisecond

type sourceState string

const (
	absent    sourceState = "absent"
	capturing sourceState = "capturing"
)

type clientState string

const (
	detached clientState = "detached"
	attached clientState = "attached"
)

type stats struct {
	in, out, dropped, overruns, socketDropped uint64
	source                                    sourceState
	client                                    clientState
	// Reported by the writer: the silence it sent in place of sound that was
	// late or absent, in how many stalls, and the late sound it dropped
	// because silence had already taken its place, in how many stalls.
	padded       time.Duration
	paddedStalls uint64
	lateDropped  time.Duration
	lateDrops    uint64
	// Time the writer skipped after a hold-up longer than catchUpLimit.
	skipped time.Duration
	// Streams that took over from an attached one of the same app.
	takeovers uint64
}

type ring struct {
	mu         sync.Mutex
	data       []frame
	head, size int
	stats      stats
	ready      chan struct{}
	// For the writer, set by capture for the most recently opened source:
	// how far behind real time the stream may fall while sound can still
	// arrive late (the wait), and the source's period.
	waitNS   atomic.Int64
	periodNS atomic.Int64
	// gadgetWait is the wait asked for a gadget card (-wait); capture keeps
	// it within what the card's queue can deliver late.
	gadgetWait time.Duration
	// streamEnd is where the attached writer's stream ends against its
	// reference (mono), 0 while no writer runs: the stream is that far ahead.
	streamEnd atomic.Int64
	// driftNS: how far the writer's reference has followed the host's
	// clock away from the phone's since the client attached, or since the
	// writer last skipped after a hold-up (it counts again from then).
	driftNS atomic.Int64

	// owner is the stream that holds the reader slot, heir the one a
	// takeover has it reserved for, lastTakeover when the last takeover
	// started (takeover.go).
	owner, heir  *reader
	lastTakeover time.Time

	// monitor is the player's tap while "Play on this phone" runs, nil
	// otherwise: capture copies each period into it (monitor.go).
	monitor atomic.Pointer[monitorTap]

	// Read by /v1/status and the wake lock, never by the audio path.
	clientChanged chan struct{}
	info          atomic.Pointer[sourceInfo] // nil while no source is open
	meter         meter
	gaps          gapMeter
}

func newRing(capacity int) *ring {
	r := &ring{data: make([]frame, capacity), ready: make(chan struct{}, 1), clientChanged: make(chan struct{}, 1), stats: stats{source: absent, client: detached}, gadgetWait: defaultWait}
	r.waitNS.Store(int64(minIdle))
	r.periodNS.Store(int64(5 * time.Millisecond))
	r.gaps.notify = make(chan struct{}, 1)
	return r
}

func (r *ring) put(src []frame) {
	r.mu.Lock()
	r.stats.in += uint64(len(src))
	lost := max(0, r.size+len(src)-len(r.data))
	r.stats.dropped += uint64(lost)
	if len(src) >= len(r.data) {
		src = src[len(src)-len(r.data):]
		r.head, r.size = 0, 0
	} else {
		r.head = (r.head + lost) % len(r.data)
		r.size -= lost
	}
	tail := (r.head + r.size) % len(r.data)
	n := copy(r.data[tail:], src)
	copy(r.data, src[n:])
	r.size += len(src)
	r.mu.Unlock()
	r.notify()
}

func (r *ring) notify() { wake(r.ready) }

func wake(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// The first frame's capture index lets a consumer detect a gap after a drop.
func (r *ring) take(dst []frame) (int, uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	first := r.stats.in - uint64(r.size)
	dst = dst[:min(r.size, len(dst))]
	n := copy(dst, r.data[r.head:])
	copy(dst[n:], r.data)
	r.head = (r.head + len(dst)) % len(r.data)
	r.size -= len(dst)
	r.stats.out += uint64(len(dst))
	return len(dst), first
}

// pending is how many frames wait in the ring.
func (r *ring) pending() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.size
}

// discard drops up to n of the oldest frames, late sound the writer will not
// send, and says how many it dropped.
func (r *ring) discard(n int) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n = min(n, r.size)
	r.head = (r.head + n) % len(r.data)
	r.size -= n
	return n
}

// padding, lateDrop and stall are the writer's reports for the status.
func (r *ring) padding(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stats.padded += d
}

func (r *ring) stall() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stats.paddedStalls++
}

func (r *ring) skip(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stats.skipped += d
}

func (r *ring) lateDrop(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stats.lateDropped += d
	r.stats.lateDrops++
}

func (r *ring) attach() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.attachLocked()
}

func (r *ring) attachLocked() bool {
	if r.stats.client == attached {
		return false
	}
	r.stats.client = attached
	r.freshLocked()
	return true
}

// freshLocked starts a new stream at the live edge, including after a long
// source outage: at an attach, and when a takeover hands the slot on.
func (r *ring) freshLocked() {
	r.stats.dropped += uint64(r.size)
	r.size = 0
	wake(r.clientChanged)
}
func (r *ring) detach() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.detachLocked()
}

func (r *ring) detachLocked() {
	r.stats.client = detached
	wake(r.clientChanged)
}

func (r *ring) setSource(s sourceState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stats.source = s
}

func (r *ring) overrun() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stats.overruns++
}

func (r *ring) socketDrop(n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stats.socketDropped += uint64(n)
}

func (r *ring) snapshot() stats {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stats
}
