package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

// Play on this phone (-monitor): the captured sound also goes to a small
// Java player (monitor/Monitor.java) that Android's app_process runs without
// an app, and that plays it on whatever Android routes media to. It reads
// next to the /v1/pcm client and never holds up the capture or that client:
// capture copies each period into a tap without waiting, one goroutine moves
// it into the player's pipe without waiting, at most monitorBudget of sound
// waits in that pipe, and what the player does not take in time is dropped
// and counted. With the option off the tap is nil and capture only looks at
// the pointer.

const (
	appProcess   = "/system/bin/app_process"
	monitorClass = "Monitor"
	monitorRate  = 48000 // the player takes this rate only
	// monitorBudget is the most sound queued toward the player, so that its
	// delay cannot grow when it is held up.
	monitorBudget = 20 * time.Millisecond
	// monitorBlock is what the player reads at a time: 5 ms.
	monitorBlock = 240
	// monitorFailures: players in a row that end at once before the option
	// is shown as not available on this phone.
	monitorFailures = 3
	// monitorStderrLines: lines of a player's stderr logged per start.
	monitorStderrLines = 10
)

// monitorTiming: how the daemon starts and stops players. Tests shorten it.
type monitorTiming struct {
	instant             time.Duration // a player that ends sooner failed at once
	backoff, maxBackoff time.Duration // the wait before a restart, doubled each time
	settled             time.Duration // a run this long starts the back-off over
	minGap              time.Duration // between two starts, whatever the reason
	eofWait, termWait   time.Duration // at a stop: after closing the pipe, after SIGTERM
	killWait            time.Duration // after SIGKILL
}

var monitorTimes = monitorTiming{instant: 3 * time.Second, backoff: time.Second, maxBackoff: 30 * time.Second, settled: time.Minute,
	minGap: time.Second, eofWait: time.Second, termWait: time.Second, killWait: time.Second}

// playerCommand is the player's command line; tests put a fake player there.
// The daemon's environment goes through unchanged, CLASSPATH added.
var playerCommand = func(jar string) *exec.Cmd {
	cmd := exec.Command(appProcess, "/", "--nice-name=pcm-monitor", monitorClass)
	cmd.Env = append(os.Environ(), "CLASSPATH="+jar)
	return cmd
}

// onMonitor lets a test reach the monitor run creates; nil otherwise.
var onMonitor func(*monitor)

// monitorTap takes each captured period for the player. put runs on the
// capture goroutine: a copy under a lock held for that copy only, and a wake
// that never waits. When the feeder is held up, the oldest frames go.
type monitorTap struct {
	mu      sync.Mutex
	buf     []frame
	n       int
	ready   chan struct{}
	dropped *atomic.Uint64
}

func newMonitorTap(capacity int, dropped *atomic.Uint64) *monitorTap {
	return &monitorTap{buf: make([]frame, capacity), ready: make(chan struct{}, 1), dropped: dropped}
}

func (t *monitorTap) put(src []frame) {
	t.mu.Lock()
	if len(src) > len(t.buf) {
		t.dropped.Add(uint64(t.n + len(src) - len(t.buf)))
		src = src[len(src)-len(t.buf):]
		t.n = 0
	} else if over := t.n + len(src) - len(t.buf); over > 0 {
		t.dropped.Add(uint64(over))
		t.n = copy(t.buf, t.buf[over:t.n])
	}
	t.n += copy(t.buf[t.n:], src)
	t.mu.Unlock()
	wake(t.ready)
}

func (t *monitorTap) take(dst []frame) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := copy(dst, t.buf[:t.n])
	t.n = copy(t.buf, t.buf[n:t.n])
	return n
}

// pipeFeed writes to the player's stdin without ever waiting. Before each
// block it asks the kernel how much the player has not read yet (FIONREAD
// on the daemon's own copy of the read end) and drops the block if it would
// put more than budget bytes in the pipe. A partly written block is finished
// first, so that frames stay whole.
type pipeFeed struct {
	w, r          *os.File
	wraw, rraw    syscall.RawConn
	budget        int
	scratch, held []byte
	pending       []byte // the rest of a partly written block, in held

	// For the functions handed to Control, bound once so that a block
	// allocates nothing.
	data     []byte
	n        int
	err      error
	queuedN  int32
	queueErr syscall.Errno
	writeFn  func(uintptr)
	queueFn  func(uintptr)
}

func newPipeFeed(w, r *os.File, budget int) (*pipeFeed, error) {
	wraw, err := w.SyscallConn()
	if err != nil {
		return nil, err
	}
	rraw, err := r.SyscallConn()
	if err != nil {
		return nil, err
	}
	p := &pipeFeed{w: w, r: r, wraw: wraw, rraw: rraw, budget: budget,
		scratch: make([]byte, 0, monitorBlock*frameBytes), held: make([]byte, 0, monitorBlock*frameBytes)}
	p.writeFn = p.writeFD
	p.queueFn = p.queueFD
	return p, nil
}

func (p *pipeFeed) writeFD(fd uintptr) {
	for {
		p.n, p.err = syscall.Write(int(fd), p.data)
		if p.err != syscall.EINTR {
			return
		}
	}
}

func (p *pipeFeed) queueFD(fd uintptr) {
	_, _, p.queueErr = syscall.Syscall(syscall.SYS_IOCTL, fd, fionread, uintptr(unsafe.Pointer(&p.queuedN)))
}

// queued is how many bytes wait in the pipe, or -1 if the kernel does not say.
func (p *pipeFeed) queued() int {
	if p.rraw.Control(p.queueFn) != nil || p.queueErr != 0 {
		return -1
	}
	return int(p.queuedN)
}

// try writes what the pipe takes now: 0 when it is full or the player is gone.
func (p *pipeFeed) try(b []byte) int {
	p.data = b
	err := p.wraw.Control(p.writeFn)
	p.data = nil
	if err != nil || p.err != nil || p.n < 0 {
		return 0
	}
	return p.n
}

// send writes one block, or reports that it was dropped.
func (p *pipeFeed) send(frames []frame) bool {
	if len(p.pending) > 0 {
		p.pending = p.pending[p.try(p.pending):]
		if len(p.pending) > 0 {
			return false
		}
	}
	size := len(frames) * frameBytes
	if q := p.queued(); q >= 0 && q+size > p.budget {
		return false
	}
	b := p.scratch[:0]
	for _, f := range frames {
		b = binary.LittleEndian.AppendUint16(b, uint16(f[0]))
		b = binary.LittleEndian.AppendUint16(b, uint16(f[1]))
	}
	n := p.try(b)
	if n == 0 {
		return false
	}
	if n < len(b) {
		p.pending = append(p.held[:0], b[n:]...)
	}
	return true
}

// playerStats is the player's latest line.
type playerStats struct {
	path                            string
	levelMS, targetMS, bufferMS     float64
	lowPointMS, stepMS              *float64
	delayMS, latencyMS              *float64
	paddedMS, droppedMS             float64
	underruns, fine, coarse, frames uint64
	raises                          uint64
}

// parsePlayerLine reads a line of key=value pairs; ok when it names the path.
func parsePlayerLine(line string) (s playerStats, ok bool) {
	for _, field := range strings.Fields(line) {
		key, value, _ := strings.Cut(field, "=")
		f, ferr := strconv.ParseFloat(value, 64)
		if ferr != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			// Out of range reads as infinite, and JSON cannot carry these:
			// the status would fail to encode.
			f, ferr = 0, strconv.ErrSyntax
		}
		u, _ := strconv.ParseUint(value, 10, 64)
		known := func() *float64 { // -1: the player could not read it
			if ferr != nil || f < 0 {
				return nil
			}
			x := f
			return &x
		}
		switch key {
		case "path":
			if value == "fast" || value == "normal" {
				s.path, ok = value, true
			}
		case "level_ms":
			s.levelMS = f
		case "target_ms":
			s.targetMS = f
		case "low_point_ms":
			s.lowPointMS = known()
		case "step_ms":
			s.stepMS = known()
		case "raises":
			s.raises = u
		case "buffer_ms":
			s.bufferMS = f
		case "delay_ms":
			s.delayMS = known()
		case "latency_ms":
			s.latencyMS = known()
		case "padded_ms":
			s.paddedMS = f
		case "dropped_ms":
			s.droppedMS = f
		case "underruns":
			s.underruns = u
		case "fine":
			s.fine = u
		case "coarse":
			s.coarse = u
		case "frames":
			s.frames = u
		}
	}
	return s, ok
}

// lineWriter hands each line written to it to line, cut at 1 KiB.
type lineWriter struct {
	buf  []byte
	line func(string)
}

func (w *lineWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		part := p
		if i >= 0 {
			part = p[:i]
		}
		if room := 1024 - len(w.buf); room > 0 {
			w.buf = append(w.buf, part[:min(room, len(part))]...)
		}
		if i < 0 {
			break
		}
		w.line(strings.TrimRight(string(w.buf), "\r"))
		w.buf = w.buf[:0]
		p = p[i+1:]
	}
	return n, nil
}

// monitor runs the player while the option is on: one at a time, restarted
// with a back-off when it ends, given up after monitorFailures that end at
// once until the option is switched again.
type monitor struct {
	ring    *ring
	jar     string
	rate    int
	wanted  atomic.Bool
	kick    chan struct{} // the option was switched
	dropped atomic.Uint64 // frames the player did not take in time
	sent    atomic.Uint64 // frames written to the player's pipe
	wakes   atomic.Uint64 // feeder passes, for the tests
	starts  atomic.Uint64 // players started, for the tests
	// opened: the running player has printed its first line, so its track is
	// open; before that, sound it does not take is not counted as dropped
	// (the Java runtime takes about a second to come up).
	opened atomic.Bool

	mu       sync.Mutex
	reason   string // why it cannot run at all: no player, another rate
	latched  string // why it stopped trying; "" while it tries
	state    string // off, starting, playing, restarting, unavailable
	lastErr  string
	restarts int
	stats    *playerStats // the running player's latest line
	pid      int          // the running player, 0 when none
	logged   int          // stderr lines logged for this player
	lastLine string       // its last stderr line
}

func newMonitor(r *ring, jar string, rate int, on bool) *monitor {
	m := &monitor{ring: r, jar: jar, rate: rate, kick: make(chan struct{}, 1), state: "off"}
	m.reason = monitorReason(jar, rate)
	m.wanted.Store(on)
	return m
}

// monitorReason says why the player cannot run at all, or "".
func monitorReason(jar string, rate int) string {
	if rate != monitorRate {
		return fmt.Sprintf("the player takes %d Hz only", monitorRate)
	}
	if jar == "" {
		return "the player is not installed (no -monitor-jar)"
	}
	if fi, err := os.Stat(jar); err != nil || fi.IsDir() {
		return "the player is not installed (" + jar + " not found)"
	}
	return ""
}

// set switches the option. Switching it on again, also while on, is a new
// try: what made it give up is forgotten and the player is looked for again.
func (m *monitor) set(on bool) {
	m.mu.Lock()
	m.wanted.Store(on)
	if on {
		m.latched = ""
		m.reason = monitorReason(m.jar, m.rate)
	}
	m.mu.Unlock()
	wake(m.kick)
}

func (m *monitor) ready() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.wanted.Load() && m.reason == "" && m.latched == ""
}

func (m *monitor) setState(state string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state = state
}

// idle shows why no player runs.
func (m *monitor) idle() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state = "off"
	if m.wanted.Load() {
		m.state = "unavailable"
	}
}

func (m *monitor) unavailable() string {
	if m.reason != "" {
		return m.reason
	}
	return m.latched
}

// run starts and stops players until ctx ends, then stops the last one and
// closes done.
func (m *monitor) run(ctx context.Context, done chan<- struct{}) {
	defer close(done)
	t := monitorTimes
	backoff, instant := t.backoff, 0
	var last time.Time
	for {
		if !m.ready() {
			m.idle()
			select {
			case <-ctx.Done():
				return
			case <-m.kick:
			}
			backoff, instant = t.backoff, 0
			continue
		}
		if wait := t.minGap - time.Since(last); !last.IsZero() && wait > 0 {
			if !m.pause(ctx, wait) {
				return
			}
			continue
		}
		last = time.Now()
		ran, err, stopped := m.play(ctx)
		if ctx.Err() != nil {
			return
		}
		if stopped {
			continue
		}
		reason := m.describe(err)
		log.Printf("monitor: %s after %v", reason, ran.Round(time.Millisecond))
		if ran < t.instant {
			instant++
		} else {
			instant = 0
		}
		if ran >= t.settled {
			backoff = t.backoff
		}
		m.mu.Lock()
		m.lastErr = reason
		if instant >= monitorFailures {
			m.latched = reason
			m.mu.Unlock()
			log.Printf("monitor: not available on this phone: %s; trying again when the option is switched again", reason)
			continue
		}
		m.restarts++
		m.state = "restarting"
		m.mu.Unlock()
		if !m.pause(ctx, backoff) {
			return
		}
		backoff = min(2*backoff, t.maxBackoff)
	}
}

// pause waits d, or less when the option is switched; false when ctx ends.
func (m *monitor) pause(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
	case <-m.kick:
	}
	return true
}

// describe says in a few words why a player ended.
func (m *monitor) describe(err error) string {
	var exit *exec.ExitError
	what := "the player ended"
	switch {
	case err == nil:
	case errors.Is(err, errFlood):
		what = err.Error()
	case errors.As(err, &exit):
		switch code := exit.ExitCode(); code {
		case -1:
			what = "the player was stopped by a signal"
			if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				what = "the player was stopped by signal " + strconv.Itoa(int(ws.Signal()))
			}
		case 2:
			what = "the player refused its options"
		case 3:
			what = "the player cannot open the audio output on this phone"
		case 4:
			what = "the audio output stopped taking sound"
		default:
			what = "the player ended with status " + strconv.Itoa(code)
		}
	default:
		what = "the player could not start: " + oneLine(err.Error())
	}
	m.mu.Lock()
	line := m.lastLine
	m.mu.Unlock()
	if line != "" {
		what += " (" + line + ")"
	}
	return what
}

// play runs one player until it ends by itself (stopped false), or until the
// option is switched off or ctx ends (stopped true): then the pipe closes,
// which ends the player at once, and SIGTERM and SIGKILL follow if it does
// not. A player that writes far more than its line a second is stopped the
// same way and counts as failed (errFlood).
func (m *monitor) play(ctx context.Context) (ran time.Duration, err error, stopped bool) {
	m.mu.Lock()
	m.state, m.stats, m.logged, m.lastLine = "starting", nil, 0, ""
	m.mu.Unlock()
	m.opened.Store(false)
	var files []*os.File // every end of the three pipes the daemon holds
	closeAll := func() {
		for _, f := range files {
			f.Close()
		}
	}
	pipe := func() (r, w *os.File) {
		if err == nil {
			if r, w, err = os.Pipe(); err == nil {
				files = append(files, r, w)
			}
		}
		return r, w
	}
	pr, pw := pipe()
	outR, outW := pipe()
	errR, errW := pipe()
	var feed *pipeFeed
	if err == nil {
		feed, err = newPipeFeed(pw, pr, int(monitorBudget)*m.rate/int(time.Second)*frameBytes)
	}
	if err != nil {
		closeAll()
		return 0, err, false
	}
	cmd := playerCommand(m.jar)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = pr, outW, errW
	playerAttrs(cmd)
	if err := startChild(cmd); err != nil {
		closeAll()
		return 0, err, false
	}
	outW.Close() // the player holds its own
	errW.Close()
	m.starts.Add(1)
	started := time.Now()
	m.mu.Lock()
	m.pid = cmd.Process.Pid
	m.mu.Unlock()
	log.Printf("monitor: player started (pid %d)", cmd.Process.Pid)
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	flood := make(chan struct{})
	var once sync.Once
	flooded := func() { once.Do(func() { close(flood) }) }
	var readers sync.WaitGroup
	readers.Add(2)
	go func() { defer readers.Done(); readLimited(outR, m.statsLine, playerOutputBudget, flooded) }()
	go func() { defer readers.Done(); readLimited(errR, m.stderrLine, playerOutputBudget, flooded) }()
	tap := newMonitorTap(m.rate/20, &m.dropped)
	quit, fed := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(fed)
		m.feed(tap, feed, quit)
	}()
	m.ring.monitor.Store(tap)
	end := func() {
		m.ring.monitor.Store(nil)
		close(quit)
		<-fed
		pw.Close() // the end of stdin: the player ends at once
		pr.Close()
	}
	// After the player is gone: its last lines are read (what it said last
	// goes into the reason), then the pipes close, which also ends a reader
	// that a grandchild holding the pipe would keep waiting.
	finish := func() {
		read := make(chan struct{})
		go func() { readers.Wait(); close(read) }()
		select {
		case <-read:
		case <-time.After(time.Second):
		}
		closeAll()
		readers.Wait()
		m.mu.Lock()
		m.pid, m.stats = 0, nil
		m.mu.Unlock()
	}
	defer finish()
	for {
		select {
		case err := <-exited:
			end()
			return time.Since(started), err, false
		case <-flood:
			end()
			stopPlayer(cmd.Process, exited)
			return time.Since(started), errFlood, false
		case <-ctx.Done():
		case <-m.kick:
			if m.wanted.Load() {
				continue
			}
		}
		break
	}
	end()
	err = stopPlayer(cmd.Process, exited)
	return time.Since(started), err, true
}

const (
	// playerOutputBudget is the most read in a second from each of the
	// player's stdout and stderr; its stats line a second is about 300 bytes.
	playerOutputBudget = 4096
	// floodSeconds: seconds in a row at the budget after which the player
	// counts as failed.
	floodSeconds = 3
)

var errFlood = errors.New("the player wrote far more than a line a second and was stopped")

// readLimited hands each line from r to line, reading at most budget bytes a
// second. At the budget it waits for the next second, so the player's writes
// wait instead of the daemon spending time on them (its threads run at
// real-time priority on the phone); after floodSeconds such seconds in a row
// it calls flood and stops reading.
func readLimited(r io.Reader, line func(string), budget int, flood func()) {
	w := &lineWriter{line: line}
	buf := make([]byte, 512)
	start, used, full := time.Now(), 0, 0
	for {
		n, err := r.Read(buf[:min(len(buf), budget-used)])
		w.Write(buf[:n])
		used += n
		if err != nil {
			return
		}
		if used >= budget {
			if full++; full >= floodSeconds {
				flood()
				return
			}
			time.Sleep(time.Until(start.Add(time.Second)))
			start, used = time.Now(), 0
		} else if time.Since(start) >= time.Second {
			start, used, full = time.Now(), 0, 0
		}
	}
}

// stopPlayer waits for a player whose stdin has been closed, then sends
// SIGTERM, then SIGKILL, each with a deadline.
func stopPlayer(p *os.Process, exited <-chan error) error {
	t := monitorTimes
	for i, wait := range []time.Duration{t.eofWait, t.termWait, t.killWait} {
		timer := time.NewTimer(wait)
		select {
		case err := <-exited:
			timer.Stop()
			return err
		case <-timer.C:
		}
		switch i {
		case 0:
			p.Signal(syscall.SIGTERM)
		case 1:
			p.Kill()
		}
	}
	log.Printf("monitor: player %d did not stop within %v of SIGKILL", p.Pid, t.killWait)
	return errors.New("the player did not stop")
}

// feed moves what the tap holds into the player's pipe, block by block,
// until quit closes. It waits only for the tap: a full pipe drops blocks.
func (m *monitor) feed(tap *monitorTap, p *pipeFeed, quit <-chan struct{}) {
	frames := make([]frame, len(tap.buf))
	for {
		select {
		case <-quit:
			return
		case <-tap.ready:
		}
		m.wakes.Add(1)
		n := tap.take(frames)
		for off := 0; off < n; off += monitorBlock {
			blk := frames[off:min(n, off+monitorBlock)]
			if p.send(blk) {
				m.sent.Add(uint64(len(blk)))
			} else if m.opened.Load() {
				m.dropped.Add(uint64(len(blk)))
			}
		}
	}
}

func (m *monitor) statsLine(line string) {
	s, ok := parsePlayerLine(line)
	if !ok {
		return
	}
	m.mu.Lock()
	first := m.stats == nil
	m.stats, m.state = &s, "playing"
	m.mu.Unlock()
	m.opened.Store(true)
	if first {
		log.Printf("monitor: playing: %s", oneLine(line))
	}
}

// oneLine keeps a child's free text to one short line of printable ASCII
// before it goes into the status, the log or the report.
func oneLine(s string) string {
	const most = 160
	b := make([]byte, 0, min(len(s), most+3))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c > 0x7e {
			c = '?'
		}
		if len(b) == most {
			return string(append(b, "..."...))
		}
		b = append(b, c)
	}
	return strings.TrimSpace(string(b))
}

func (m *monitor) stderrLine(line string) {
	line = oneLine(line)
	if line == "" {
		return
	}
	m.mu.Lock()
	m.lastLine = line
	m.logged++
	logIt := m.logged <= monitorStderrLines
	m.mu.Unlock()
	if logIt {
		log.Printf("monitor: player says: %s", line)
	}
}

// monitorReport is the status's "monitor" object; the field names are
// documented in README.md.
type monitorReport struct {
	Wanted            bool     `json:"wanted"`
	Available         bool     `json:"available"`
	State             string   `json:"state"`
	Path              *string  `json:"path"`
	LevelMS           *float64 `json:"level_ms"`
	LowPointMS        *float64 `json:"low_point_ms"`
	TargetMS          *float64 `json:"target_ms"`
	StepMS            *float64 `json:"step_ms"`
	CushionRaises     uint64   `json:"cushion_raises"`
	DelayMS           *float64 `json:"delay_ms"`
	LatencyMS         *float64 `json:"latency_ms"`
	Underruns         uint64   `json:"underruns"`
	FineCorrections   uint64   `json:"fine_corrections"`
	CoarseCorrections uint64   `json:"coarse_corrections"`
	PaddedMS          float64  `json:"padded_ms"`
	PlayerDroppedMS   float64  `json:"player_dropped_ms"`
	Restarts          int      `json:"restarts"`
	DroppedMS         float64  `json:"dropped_ms"`
	LastError         string   `json:"last_error"`
}

func (m *monitor) report() monitorReport {
	if m == nil {
		return monitorReport{State: "off", LastError: "no player in this run"}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	r := monitorReport{Wanted: m.wanted.Load(), Available: m.unavailable() == "", State: m.state, Restarts: m.restarts,
		DroppedMS: tenths(duration(int(m.dropped.Load()), monitorRate)), LastError: m.lastErr}
	if why := m.unavailable(); why != "" {
		r.LastError = why
	}
	if s := m.stats; s != nil {
		path, level, target := s.path, s.levelMS, s.targetMS
		r.Path, r.LevelMS, r.TargetMS, r.DelayMS, r.LatencyMS = &path, &level, &target, s.delayMS, s.latencyMS
		r.LowPointMS, r.StepMS, r.CushionRaises = s.lowPointMS, s.stepMS, s.raises
		r.Underruns, r.FineCorrections, r.CoarseCorrections = s.underruns, s.fine, s.coarse
		r.PaddedMS, r.PlayerDroppedMS = s.paddedMS, s.droppedMS
	}
	return r
}

// running is the player's pid, 0 when none runs (tests).
func (m *monitor) running() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pid
}
