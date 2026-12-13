package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// TestFakePlayerHelper is the player the monitor tests start in place of
// app_process: the test binary run again, in the directory named by
// PCM_BRIDGE_FAKE_PLAYER. It notes its pid (pid-PID) and start time
// (starts), and the file "mode" says what it does:
//
//	play    read stdin in 960-byte blocks into got-PID and print a stats
//	        line every 50 ms; end at the end of stdin, as the real player does
//	noread  never read stdin; print stats lines; SIGTERM ends it
//	stuck   never read stdin; ignore SIGTERM; only SIGKILL ends it
//	short   read stdin for 600 ms, then end with status 1
//	fail    say it cannot open the audio output and end with status 3
//	eofonly ignore SIGTERM, read stdin; at its end note "eof" and end
//	exit1   end with status 1 at once
//	nan     like play, with NaN and infinite numbers in its line
//	floodout, flooderr  write lines to stdout or stderr as fast as it can
//	slowstart  wait a second before its first line and before reading
//	dirty   write escape codes, non-ASCII and a 1000-byte line to stderr, end with 3
func TestFakePlayerHelper(t *testing.T) {
	dir := os.Getenv("PCM_BRIDGE_FAKE_PLAYER")
	if dir == "" {
		t.Skip("runs only as the fake player of the monitor tests")
	}
	pid := os.Getpid()
	os.WriteFile(filepath.Join(dir, "pid-"+strconv.Itoa(pid)), nil, 0o600)
	if f, err := os.OpenFile(filepath.Join(dir, "starts"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		fmt.Fprintln(f, time.Now().UnixNano())
		f.Close()
	}
	mode, _ := os.ReadFile(filepath.Join(dir, "mode"))
	var frames atomic.Int64
	stats := func() {
		for range time.Tick(50 * time.Millisecond) {
			fmt.Printf("path=fast level_ms=10.0 low_point_ms=6.0 target_ms=6.0 step_ms=4.0 buffer_ms=130.0 delay_ms=21.5 latency_ms=-1 underruns=0 padded_ms=10.0 dropped_ms=0.0 fine=1 coarse=1 raises=0 frames=%d\n", frames.Load())
		}
	}
	read := func() {
		got, _ := os.Create(filepath.Join(dir, "got-"+strconv.Itoa(pid)))
		block := make([]byte, 960)
		for {
			if _, err := io.ReadFull(os.Stdin, block); err != nil {
				got.Close()
				os.Exit(0)
			}
			got.Write(block)
			frames.Add(240)
		}
	}
	switch strings.TrimSpace(string(mode)) {
	case "eofonly":
		signal.Ignore(syscall.SIGTERM)
		io.Copy(io.Discard, os.Stdin)
		os.WriteFile(filepath.Join(dir, "eof-"+strconv.Itoa(pid)), nil, 0o600)
		os.Exit(0)
	case "exit1":
		os.Exit(1)
	case "nan":
		go func() {
			for range time.Tick(50 * time.Millisecond) {
				fmt.Println("path=fast level_ms=NaN low_point_ms=+Inf target_ms=-Inf step_ms=4.0 delay_ms=NaN latency_ms=Inf padded_ms=nan dropped_ms=1e999 fine=1 coarse=1")
			}
		}()
		read()
	case "floodout", "flooderr":
		w := os.Stdout
		if strings.TrimSpace(string(mode)) == "flooderr" {
			w = os.Stderr
		}
		line := []byte("path=fast level_ms=10.0 target_ms=6.0 " + strings.Repeat("x", 200) + "\n")
		for {
			w.Write(line)
		}
	case "slowstart":
		time.Sleep(time.Second)
		go stats()
		read()
	case "dirty":
		fmt.Fprintln(os.Stderr, "\x1b[31merror:\x1b[0m caf\u00e9 \u2603 bell\a "+strings.Repeat("y", 1000))
		os.Exit(3)
	case "fail":
		fmt.Fprintln(os.Stderr, "error: cannot open the audio output: no output device")
		os.Exit(3)
	case "stuck":
		signal.Ignore(syscall.SIGTERM)
		stats()
	case "noread":
		stats()
	case "short":
		go read()
		time.Sleep(600 * time.Millisecond)
		os.Exit(1)
	default:
		go stats()
		read()
	}
}

// useFakePlayer makes the daemon start the fake player in dir.
func useFakePlayer(dir string) {
	self, err := os.Executable()
	if err != nil {
		panic(err)
	}
	playerCommand = func(string) *exec.Cmd {
		cmd := exec.Command(self, "-test.run=^TestFakePlayerHelper$")
		// A test binary built with -race sleeps a second at exit unless told
		// not to; a real player ends at once.
		cmd.Env = append(os.Environ(), "PCM_BRIDGE_FAKE_PLAYER="+dir, "GORACE=atexit_sleep_ms=0")
		return cmd
	}
}

// fakePlayer sets up a fake player in mode with short timings, and returns
// its directory and a jar file for -monitor-jar. Players left behind by a
// failed test are killed at the end.
func fakePlayer(t *testing.T, mode string) (dir, jar string) {
	t.Helper()
	dir = t.TempDir()
	setMode(t, dir, mode)
	jar = filepath.Join(dir, "fake.jar")
	must(t, os.WriteFile(jar, nil, 0o600))
	saved, savedTimes := playerCommand, monitorTimes
	useFakePlayer(dir)
	// The fake player takes up to about 100 ms to start under -race.
	monitorTimes = monitorTiming{instant: 400 * time.Millisecond, backoff: 50 * time.Millisecond, maxBackoff: 800 * time.Millisecond,
		settled: 5 * time.Second, minGap: 20 * time.Millisecond, eofWait: 300 * time.Millisecond, termWait: 300 * time.Millisecond, killWait: 300 * time.Millisecond}
	t.Cleanup(func() {
		playerCommand, monitorTimes = saved, savedTimes
		for _, pid := range playerPIDs(dir) {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	return dir, jar
}

func setMode(t *testing.T, dir, mode string) {
	must(t, os.WriteFile(filepath.Join(dir, "mode"), []byte(mode), 0o600))
}

// playerPIDs lists every fake player started in dir.
func playerPIDs(dir string) []int {
	files, _ := filepath.Glob(filepath.Join(dir, "pid-*"))
	var pids []int
	for _, f := range files {
		if pid, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(f), "pid-")); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
}

// gone: no process has this pid any more (a zombie still has it).
func gone(pid int) bool { return syscall.Kill(pid, 0) == syscall.ESRCH }

func allGone(t *testing.T, dir string, within time.Duration) {
	t.Helper()
	pids := playerPIDs(dir)
	if len(pids) == 0 {
		t.Fatal("no player was started")
	}
	for deadline := time.Now().Add(within); ; time.Sleep(20 * time.Millisecond) {
		left := 0
		for _, pid := range pids {
			if !gone(pid) {
				left++
			}
		}
		if left == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d players still running %v after the stop", left, len(pids), within)
		}
	}
}

func starts(dir string) []time.Time {
	text, _ := os.ReadFile(filepath.Join(dir, "starts"))
	var list []time.Time
	for _, l := range strings.Fields(string(text)) {
		if ns, err := strconv.ParseInt(l, 10, 64); err == nil {
			list = append(list, time.Unix(0, ns))
		}
	}
	return list
}

// until polls cond every 10 ms for up to within.
func until(t *testing.T, within time.Duration, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(within); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %v", what, within)
		}
	}
}

// startDaemon runs the daemon with c and returns its address, the monitor,
// the ring and the stop. The tone source stands in for ALSA; a file source
// stays (startRun always takes the tone).
func startDaemon(t *testing.T, c config) (string, *monitor, *ring, func()) {
	t.Helper()
	if c.kind == "alsa" {
		c.kind = "tone"
	}
	l, err := listen("127.0.0.1:0")
	must(t, err)
	c.addr = l.Addr().String()
	l.Close()
	var mon *monitor
	var r *ring
	onMonitor = func(m *monitor) { mon = m }
	onRing = func(got *ring) { r = got }
	t.Cleanup(func() { onMonitor, onRing = nil, nil })
	ctx, cancel := context.WithCancel(t.Context())
	errc := make(chan error, 1)
	go func() { errc <- run(ctx, c, newFakePhone(t).env) }()
	base := "http://" + c.addr
	until(t, 5*time.Second, "the daemon answers", func() bool {
		res, err := http.Get(base + "/v1/status")
		if err == nil {
			res.Body.Close()
		}
		return err == nil
	})
	stopped := false
	return base, mon, r, func() {
		t.Helper()
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case err := <-errc:
			if err != nil {
				t.Fatal("run:", err)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("run did not return")
		}
	}
}

// The tap keeps the newest frames when the feeder is held up, and counts
// the rest.
func TestMonitorTap(t *testing.T) {
	var dropped atomic.Uint64
	tap := newMonitorTap(480, &dropped)
	period := make([]frame, 240)
	for i := range 3 {
		for j := range period {
			period[j] = frame{int16(i), int16(j)}
		}
		tap.put(period)
	}
	got := make([]frame, 480)
	if n := tap.take(got); n != 480 || got[0] != (frame{1, 0}) || got[479] != (frame{2, 239}) || dropped.Load() != 240 {
		t.Fatalf("took %d, first %v, last %v, dropped %d", n, got[0], got[479], dropped.Load())
	}
	tap.put(make([]frame, 1000))
	if n := tap.take(got); n != 480 || dropped.Load() != 240+520 {
		t.Fatalf("took %d, dropped %d", n, dropped.Load())
	}
	if n := tap.take(got); n != 0 {
		t.Fatalf("took %d from an empty tap", n)
	}
}

// The pipe toward the player never holds more than the budget: with nobody
// reading, 20 ms (four blocks) go in and every further block is refused
// without waiting; each block read makes room for one more; what went in
// comes out whole and in order.
func TestMonitorPipeBound(t *testing.T) {
	r, w, err := os.Pipe()
	must(t, err)
	defer r.Close()
	defer w.Close()
	p, err := newPipeFeed(w, r, 3840)
	must(t, err)
	block := func(id int) []frame {
		b := make([]frame, 240)
		for i := range b {
			b[i] = frame{int16(id), int16(i)}
		}
		return b
	}
	accepted := 0
	start := time.Now()
	for id := range 100 {
		if p.send(block(id)) {
			accepted++
		}
	}
	if accepted != 4 || time.Since(start) > time.Second {
		t.Fatalf("%d of 100 blocks went in (want 4, the 20 ms budget) in %v", accepted, time.Since(start))
	}
	if q := p.queued(); q != 3840 {
		t.Fatalf("the kernel says %d bytes wait, want 3840", q)
	}
	buf := make([]byte, 960)
	_, err = io.ReadFull(r, buf)
	must(t, err)
	if !p.send(block(100)) || p.send(block(101)) {
		t.Fatal("one block read did not make room for exactly one more")
	}
	rest := make([]byte, 4*960)
	_, err = io.ReadFull(r, rest)
	must(t, err)
	for i, id := range []int{1, 2, 3, 100} {
		b := rest[i*960 : (i+1)*960]
		if int16(binary.LittleEndian.Uint16(b)) != int16(id) || int16(binary.LittleEndian.Uint16(b[958:])) != 239 {
			t.Fatalf("block %d came out as %v...", id, b[:8])
		}
	}
}

func TestPlayerLine(t *testing.T) {
	s, ok := parsePlayerLine("path=normal level_ms=31.5 low_point_ms=10.4 target_ms=15.0 step_ms=20.0 buffer_ms=130.0 delay_ms=-1 latency_ms=88 underruns=2 padded_ms=30.0 dropped_ms=1.5 fine=7 coarse=1 raises=1 frames=96000")
	if !ok || s.path != "normal" || s.levelMS != 31.5 || s.targetMS != 15 || s.delayMS != nil || s.latencyMS == nil || *s.latencyMS != 88 ||
		s.lowPointMS == nil || *s.lowPointMS != 10.4 || s.stepMS == nil || *s.stepMS != 20 || s.raises != 1 ||
		s.underruns != 2 || s.fine != 7 || s.coarse != 1 || s.frames != 96000 || s.droppedMS != 1.5 {
		t.Fatalf("%+v", s)
	}
	if s, _ := parsePlayerLine("path=normal low_point_ms=-1 step_ms=40.0"); s.lowPointMS != nil {
		t.Fatalf("a low point not measured yet: %+v", s)
	}
	if _, ok := parsePlayerLine("note: urgent audio priority not set"); ok {
		t.Fatal("a line without a path counted")
	}
	var lines []string
	w := &lineWriter{line: func(l string) { lines = append(lines, l) }}
	io.WriteString(w, "a=1 b")
	io.WriteString(w, "=2\r\nc=3\n"+strings.Repeat("x", 3000)+"\n")
	if len(lines) != 3 || lines[0] != "a=1 b=2" || lines[1] != "c=3" || len(lines[2]) != 1024 {
		t.Fatalf("%q", lines)
	}
}

// noise writes seconds of seeded random stereo frames at 48 kHz.
func noise(t *testing.T, seconds int) (string, []byte) {
	data := make([]byte, seconds*48000*frameBytes)
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range data {
		data[i] = byte(rng.Uint32())
	}
	path := filepath.Join(t.TempDir(), "noise.raw")
	must(t, os.WriteFile(path, data, 0o600))
	return path, data
}

// contiguous says whether got is one unbroken run of the source.
func contiguous(source, got []byte) bool {
	if len(got) < 64 {
		return false
	}
	at := bytes.Index(source, got[:64])
	return at >= 0 && at%frameBytes == 0 && at+len(got) <= len(source) && bytes.Equal(source[at:at+len(got)], got)
}

// With the option off, on with a player that reads, and on with a player
// that never reads its stdin, the AirAudio client gets the source's frames
// bit for bit, as 0.4.2 sent them: one unbroken run of the file. A run in
// which the writer itself reports padding, drops or skips (the Mac held it
// up) is tried again, up to three times.
func TestMonitorClientBytesUnchanged(t *testing.T) {
	quietLog(t)
	path, source := noise(t, 8)
	for _, mode := range []string{"off", "play", "noread"} {
		ok := false
		for try := 1; try <= 3 && !ok; try++ {
			c := defaults()
			c.kind, c.path = "file", path
			var dir string
			if mode != "off" {
				dir, c.monitorJar = fakePlayer(t, mode)
				c.monitor = "on"
			}
			base, mon, r, stop := startDaemon(t, c)
			if mode != "off" {
				until(t, 5*time.Second, mode+": the player runs", func() bool { return mon.running() != 0 && r.monitor.Load() != nil })
			}
			res, err := http.Get(base + "/v1/pcm?rate=48000")
			must(t, err)
			got := make([]byte, 44+2*48000*frameBytes)
			_, err = io.ReadFull(res.Body, got)
			res.Body.Close()
			must(t, err)
			s := getStatus(t, base)
			sent, dropped := mon.sent.Load(), mon.dropped.Load()
			stop()
			if s.Stream.PaddedMS != 0 || s.Stream.LateDroppedMS != 0 || s.Stream.SkippedMS != 0 || s.Counters.SocketFramesDropped != 0 {
				t.Logf("%s, try %d: the writer reported padding %v ms, drops %v ms, skips %v ms, socket drops %d; trying again",
					mode, try, s.Stream.PaddedMS, s.Stream.LateDroppedMS, s.Stream.SkippedMS, s.Counters.SocketFramesDropped)
				continue
			}
			ok = true
			if try > 1 {
				t.Logf("%s: clean on try %d", mode, try)
			}
			if !contiguous(source, got[44:]) {
				t.Errorf("%s: the client's 2 s are not the file's frames bit for bit", mode)
			}
			switch mode {
			case "off":
				if sent != 0 || dropped != 0 || r.monitor.Load() != nil {
					t.Errorf("off: %d frames sent to a player, %d dropped", sent, dropped)
				}
			case "play":
				// The player got the sound too, bit for bit, unless the Mac
				// held the feeder up.
				gotPlayer, _ := os.ReadFile(filepath.Join(dir, "got-"+strconv.Itoa(playerPIDs(dir)[0])))
				if sent < 48000 || dropped == 0 && !contiguous(source, gotPlayer) {
					t.Errorf("play: %d frames sent, %d dropped, the player's %d bytes contiguous %t", sent, dropped, len(gotPlayer), contiguous(source, gotPlayer))
				}
			case "noread":
				if sent > 960 || dropped < 48000 {
					t.Errorf("noread: %d frames sent (budget 960), %d dropped", sent, dropped)
				}
			}
		}
		if !ok {
			t.Errorf("%s: the writer reported padding, drops or skips in all 3 tries", mode)
		}
	}
}

// A player that never reads gets at most the 20 ms budget; the rest is
// dropped and counted, block by block, with one feeder pass per captured
// period at most (nothing spins), and the status says so.
func TestMonitorBacklogBounded(t *testing.T) {
	quietLog(t)
	_, jar := fakePlayer(t, "noread")
	c := defaults()
	c.monitor, c.monitorJar = "on", jar
	base, mon, r, stop := startDaemon(t, c)
	defer stop()
	// Drops count once the player has printed its first line.
	until(t, 5*time.Second, "the player runs", func() bool { return mon.running() != 0 && r.monitor.Load() != nil && mon.opened.Load() })
	in0 := r.snapshot().in
	time.Sleep(1500 * time.Millisecond)
	in := r.snapshot().in - in0
	sent, dropped, wakes := mon.sent.Load(), mon.dropped.Load(), mon.wakes.Load()
	if sent > 960 {
		t.Fatalf("%d frames went to a player that does not read; the budget is 960", sent)
	}
	if dropped+sent+2*240 < in || dropped < in-960-2*240 || dropped > in+2*240 {
		t.Fatalf("captured %d frames since the player started, sent %d, dropped %d", in, sent, dropped)
	}
	if periods := r.snapshot().in / 240; wakes > periods+10 {
		t.Fatalf("%d feeder passes for %d periods", wakes, periods)
	}
	s := getStatus(t, base)
	if s.Monitor.DroppedMS < 1000 || s.Monitor.State != "playing" || !s.Monitor.Wanted || !s.Monitor.Available {
		t.Fatalf("status: %+v", s.Monitor)
	}
}

// A player that ends after a while is started again, each wait twice the
// one before, and the status counts the restarts and says why.
func TestMonitorRestartsWithBackoff(t *testing.T) {
	quietLog(t)
	dir, jar := fakePlayer(t, "short")
	c := defaults()
	c.monitor, c.monitorJar = "on", jar
	base, _, _, stop := startDaemon(t, c)
	defer stop()
	until(t, 15*time.Second, "five starts", func() bool { return len(starts(dir)) >= 5 })
	s := starts(dir)
	// Each run lasts about 600 ms plus the start; the waits are 50, 100,
	// 200 and 400 ms.
	first, last := s[1].Sub(s[0]), s[4].Sub(s[3])
	if last-first < 200*time.Millisecond {
		t.Fatalf("restart gaps %v then %v: no back-off", first, last)
	}
	st := getStatus(t, base).Monitor
	if st.Restarts < 4 || !strings.Contains(st.LastError, "status 1") || !st.Available {
		t.Fatalf("status: %+v", st)
	}
}

// Players that cannot open the audio output end at once: after three the
// option shows "not available" with the reason, and nothing is started
// again until it is switched again.
func TestMonitorGivesUpAfterInstantFailures(t *testing.T) {
	quietLog(t)
	dir, jar := fakePlayer(t, "fail")
	c := defaults()
	c.monitor, c.monitorJar = "on", jar
	base, mon, _, stop := startDaemon(t, c)
	defer stop()
	until(t, 10*time.Second, "not available", func() bool { return getStatus(t, base).Monitor.State == "unavailable" })
	time.Sleep(time.Second)
	st := getStatus(t, base).Monitor
	if n := len(starts(dir)); n != 3 || st.Available || !st.Wanted || !strings.Contains(st.LastError, "cannot open the audio output") {
		t.Fatalf("%d starts; status %+v", n, st)
	}
	mon.set(false)
	until(t, 5*time.Second, "off", func() bool { return getStatus(t, base).Monitor.State == "off" })
	mon.set(true)
	until(t, 10*time.Second, "three more tries", func() bool { return len(starts(dir)) == 6 })
	until(t, 5*time.Second, "not available again", func() bool { return getStatus(t, base).Monitor.State == "unavailable" })
	time.Sleep(500 * time.Millisecond)
	if n := len(starts(dir)); n != 6 {
		t.Fatalf("%d starts after giving up again", n)
	}
}

// Without the player the option is shown as not available, and the daemon
// runs as usual.
func TestMonitorWithoutPlayer(t *testing.T) {
	quietLog(t)
	for _, jar := range []string{"", filepath.Join(t.TempDir(), "missing.jar")} {
		c := defaults()
		c.monitor, c.monitorJar = "on", jar
		base, _, _, stop := startDaemon(t, c)
		st := getStatus(t, base).Monitor
		stop()
		if st.State != "unavailable" || st.Available || !st.Wanted || !strings.Contains(st.LastError, "not installed") {
			t.Errorf("jar %q: %+v", jar, st)
		}
	}
	if why := monitorReason("x", 44100); !strings.Contains(why, "48000") {
		t.Fatal(why)
	}
	c := defaults()
	c.monitor = "maybe"
	if err := c.validate(); err == nil || c.monitor != "maybe" || defaults().monitor != "off" {
		t.Fatal("-monitor maybe accepted, or the default is not off")
	}
}

// Stopping the daemon ends its player: at the end of its stdin, or with
// SIGTERM and SIGKILL when it neither reads nor obeys SIGTERM.
func TestMonitorStopLeavesNoPlayer(t *testing.T) {
	quietLog(t)
	for _, mode := range []string{"play", "stuck"} {
		dir, jar := fakePlayer(t, mode)
		c := defaults()
		c.monitor, c.monitorJar = "on", jar
		_, mon, _, stop := startDaemon(t, c)
		until(t, 5*time.Second, mode+": the player runs", func() bool { return mon.running() != 0 })
		began := time.Now()
		stop()
		took := time.Since(began)
		allGone(t, dir, time.Second)
		if mode == "play" && took > time.Second || took > 3*time.Second {
			t.Errorf("%s: the stop took %v", mode, took)
		}
	}
}

// A daemon killed hard leaves no player behind: the end of its stdin ends it
// (and on Linux the kernel kills it too).
func TestMonitorHardKillLeavesNoPlayer(t *testing.T) {
	dir, jar := fakePlayer(t, "play")
	l, err := listen("127.0.0.1:0")
	must(t, err)
	addr := l.Addr().String()
	l.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestMainHelper$")
	cmd.Env = append(os.Environ(), "PCM_BRIDGE_MAIN=-source tone -monitor on -monitor-jar "+jar+" -listen "+addr, "PCM_BRIDGE_FAKE_MONITOR="+dir)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	must(t, cmd.Start())
	defer cmd.Process.Kill()
	until(t, 10*time.Second, "the daemon's player gets sound", func() bool {
		pids := playerPIDs(dir)
		if len(pids) != 1 {
			return false
		}
		fi, err := os.Stat(filepath.Join(dir, "got-"+strconv.Itoa(pids[0])))
		return err == nil && fi.Size() > 0
	})
	must(t, cmd.Process.Kill())
	cmd.Wait()
	allGone(t, dir, 3*time.Second)
}

// The switch on the page: "on" and "off" apply at once, without a restart,
// while an AirAudio client keeps streaming; each is saved in the config file
// with every other line kept.
func TestMonitorLiveSwitch(t *testing.T) {
	quietLog(t)
	savedCooldown := settingsCooldown
	settingsCooldown = 0
	t.Cleanup(func() { settingsCooldown = savedCooldown })
	dir, jar := fakePlayer(t, "play")
	c := defaults()
	c.monitorJar = jar
	c.configFile = filepath.Join(t.TempDir(), "config")
	must(t, os.WriteFile(c.configFile, []byte(handWritten), 0o600))
	base, mon, _, stop := startDaemon(t, c)
	defer stop()

	res, err := http.Get(base + "/v1/pcm?rate=48000")
	must(t, err)
	defer res.Body.Close()
	var streamed atomic.Int64
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := res.Body.Read(buf)
			streamed.Add(int64(n))
			if err != nil {
				return
			}
		}
	}()
	flowing := func(when string) {
		t.Helper()
		before := streamed.Load()
		time.Sleep(300 * time.Millisecond)
		if got := streamed.Load() - before; got < 300*48*frameBytes/2 {
			t.Fatalf("%s: the client got %d bytes in 300 ms", when, got)
		}
	}
	// The settings answer 2 requests a second: wait out a 429.
	settings := func(method, body string) (int, []byte) {
		for {
			req, err := http.NewRequest(method, base+"/v1/settings", strings.NewReader(body))
			must(t, err)
			req.Header.Set("Content-Type", "application/json")
			res, err := http.DefaultClient.Do(req)
			must(t, err)
			b, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if res.StatusCode != http.StatusTooManyRequests {
				return res.StatusCode, b
			}
			time.Sleep(300 * time.Millisecond)
		}
	}
	read := func() settingsReport {
		_, b := settings("GET", "")
		var r settingsReport
		must(t, json.Unmarshal(b, &r))
		return r
	}
	post := func(body string) (int, string) {
		code, b := settings("POST", body)
		return code, string(b)
	}
	r := read()
	if r.Monitor != "off" || r.Running["monitor"] != "off" || !r.MonitorAvailable || r.MonitorReason != "" || len(r.Offer["monitor"]) != 2 {
		t.Fatalf("%+v", r)
	}
	uptime := getStatus(t, base).UptimeS
	flowing("before")
	if code, body := post(`{"monitor":"on","token":"` + r.Token + `"}`); code != 200 || !strings.Contains(body, `"restarting":false`) {
		t.Fatalf("on: %d %s", code, body)
	}
	until(t, 5*time.Second, "playing", func() bool { return getStatus(t, base).Monitor.State == "playing" })
	pid := mon.running()
	text, _ := os.ReadFile(c.configFile)
	if cfg := parseConfig(string(text)); cfg.monitor != "on" || cfg.gadget != "uac2" || cfg.adb != "off" || cfg.requests != "32" || cfg.wait != "30" ||
		!strings.Contains(string(text), "NOPE=1\r\n") || !strings.HasPrefix(string(text), "# my settings\r\n") || !strings.Contains(string(text), "GADGET = off\r\n") {
		t.Fatalf("config after on: %q", text)
	}
	if r := read(); r.Monitor != "on" || r.Running["monitor"] != "on" {
		t.Fatalf("%+v", r)
	}
	flowing("while the player runs")
	if code, body := post(`{"monitor":"off","token":"` + r.Token + `"}`); code != 200 || !strings.Contains(body, `"monitor":"off"`) {
		t.Fatalf("off: %d %s", code, body)
	}
	until(t, 3*time.Second, "the player ends", func() bool { return gone(pid) })
	until(t, 3*time.Second, "off", func() bool { return getStatus(t, base).Monitor.State == "off" })
	flowing("after")
	if text, _ := os.ReadFile(c.configFile); parseConfig(string(text)).monitor != "off" {
		t.Fatalf("config after off: %q", text)
	}
	if s := getStatus(t, base); s.UptimeS < uptime || !s.Client.Attached {
		t.Fatalf("the bridge restarted or the client left: uptime %d after %d, attached %t", s.UptimeS, uptime, s.Client.Attached)
	}
	if n := len(playerPIDs(dir)); n != 1 {
		t.Fatalf("%d players started for one switch on", n)
	}
	stop()
	allGone(t, dir, time.Second)
}

// The monitor setting: MONITOR=on|off only, kept with every other key on a
// rewrite; a change of it alone is applied without a restart, and the
// guards of the other settings hold for it.
func TestMonitorSettingGuards(t *testing.T) {
	for text, want := range map[string]string{"": "off", "MONITOR=on\n": "on", "MONITOR=off\n": "off", "MONITOR=\"on\"\n": "on",
		"MONITOR=ON\n": "off", "MONITOR=yes\n": "off", "MONITOR=on \n": "off", "MONITOR=1\n": "off", "MONITOR=on\nMONITOR=bad\n": "on"} {
		if got := parseConfig(text).monitor; got != want {
			t.Errorf("%q: %s, want %s", text, got, want)
		}
	}
	out := rewriteConfig(handWritten+"\r\nMONITOR=off\r\nMONITOR=on\r\n", setting{"MONITOR", "on"})
	if want := handWritten + "\r\nMONITOR=on\n"; out != want {
		t.Fatalf("rewritten:\n%q\nwant\n%q", out, want)
	}
	if c := parseConfig(rewriteConfig(handWritten, setting{"MONITOR", "on"})); c != (moduleConfig{gadget: "uac2", adb: "off", requests: "32", wait: "30", monitor: "on"}) {
		t.Fatalf("%+v", c)
	}
	if out := rewriteConfig("", setting{"GADGET", "off"}, setting{"ADB", "keep"}, setting{"MONITOR", "on"}); out != "GADGET=off\nADB=keep\nMONITOR=on\n" {
		t.Fatalf("new file %q", out)
	}

	path := filepath.Join(t.TempDir(), "config")
	must(t, os.WriteFile(path, []byte(handWritten), 0o600))
	var restarts atomic.Int32
	set := newSettingsSource(path, "uac2", "off", func() { restarts.Add(1) })
	set.started = time.Time{}
	jar := filepath.Join(t.TempDir(), "p.jar")
	must(t, os.WriteFile(jar, nil, 0o600))
	set.monitor = newMonitor(newRing(1920), jar, 48000, false)
	srv := startSettingsSite(t, set)
	token := srv.read(t).Token
	own := strings.Replace(srv.base, "127.0.0.1", "localhost", 1)
	for _, tc := range []struct {
		name, body, contentType, origin string
		want                            int
	}{
		{"no token", `{"monitor":"on"}`, "application/json", "", 403},
		{"foreign page", `{"monitor":"on","token":"` + token + `"}`, "application/json", "http://evil.example", 403},
		{"a form", "monitor=on&token=" + token, "application/x-www-form-urlencoded", "", 415},
		{"unknown value", `{"monitor":"yes","token":"` + token + `"}`, "application/json", "", 400},
		{"upper case", `{"monitor":"ON","token":"` + token + `"}`, "application/json", "", 400},
		{"with half the others", `{"monitor":"on","gadget":"uac2","token":"` + token + `"}`, "application/json", "", 400},
		{"nothing to change", `{"token":"` + token + `"}`, "application/json", "", 400},
		{"unknown field", `{"monitor":"on","volume":1,"token":"` + token + `"}`, "application/json", "", 400},
		{"null", `{"monitor":null,"token":"` + token + `"}`, "application/json", "", 400},
	} {
		if got := srv.post(t, tc.body, tc.contentType, tc.origin); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
	if text, _ := os.ReadFile(path); string(text) != handWritten || set.monitor.wanted.Load() {
		t.Fatalf("a refused change touched the file or the switch: %q", text)
	}
	if got := srv.post(t, `{"monitor":"on","token":"`+token+`"}`, "application/json", own); got != 200 {
		t.Fatalf("switch on from this page: %d", got)
	}
	text, _ := os.ReadFile(path)
	if !set.monitor.wanted.Load() || parseConfig(string(text)).monitor != "on" || !strings.HasPrefix(string(text), handWritten) {
		t.Fatalf("after on: wanted %t, %q", set.monitor.wanted.Load(), text)
	}
	// All three at once: saved, and the restart the other two need.
	if got := srv.post(t, `{"gadget":"auto","adb":"keep","monitor":"off","token":"`+token+`"}`, "application/json", ""); got != 202 {
		t.Fatalf("all three: %d", got)
	}
	text, _ = os.ReadFile(path)
	if c := parseConfig(string(text)); c.gadget != "auto" || c.adb != "keep" || c.monitor != "off" {
		t.Fatalf("after all three: %q", text)
	}
	until(t, 2*time.Second, "the restart", func() bool { return restarts.Load() == 1 })
	time.Sleep(200 * time.Millisecond)
	if restarts.Load() != 1 {
		t.Fatalf("%d restarts", restarts.Load())
	}
}

// startSettingsSite serves set the way the daemon does.
func startSettingsSite(t *testing.T, set *settingsSource) *settingsServer {
	l, err := listen("127.0.0.1:0")
	must(t, err)
	r := newRing(1920)
	st := &statusSource{started: time.Now(), ring: r, rate: 48000, pick: newCardPicker(), monitor: set.monitor}
	rep := &reportSource{env: gadgetEnv{props: func() map[string]string { return nil }}, asound: t.TempDir(), settings: set}
	srv := &http.Server{Handler: &site{&endpoint{r, 48000, nil}, st, nil, set, rep, nil, nil}}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return &settingsServer{base: "http://" + l.Addr().String(), path: set.path}
}

// tapRing puts a monitor tap on r with a feeder that takes everything, as
// a player that keeps up would; the function returned takes it away.
func tapRing(r *ring) func() {
	var dropped atomic.Uint64
	tap := newMonitorTap(48000/20, &dropped)
	r.monitor.Store(tap)
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		frames := make([]frame, len(tap.buf))
		for {
			select {
			case <-quit:
				return
			case <-tap.ready:
				tapped.Add(int64(tap.take(frames)))
			}
		}
	}()
	return func() {
		r.monitor.Store(nil)
		close(quit)
		<-done
	}
}

// The stream rule is the same with a player attached: on the virtual clock,
// through the real capture loop and writer, stalls, pauses, bursts and
// delayed sound give exactly the same stream with and without the tap.
func TestMonitorStreamRuleUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name string
		e    event
	}{
		{"stall 60 ms", event{at: time.Second, length: 60 * time.Millisecond}},
		{"stall 100 ms", event{at: time.Second, length: 100 * time.Millisecond}},
		{"pause 30 ms", event{at: time.Second, length: 30 * time.Millisecond, pause: true}},
		{"pause 0.5 s with a burst", event{at: time.Second, length: 500 * time.Millisecond, pause: true, burst: 6}},
		{"delayed in two steps", event{at: time.Second, length: 30 * time.Millisecond, oneFirst: true, spread: 10 * time.Millisecond}},
	} {
		without := runRealtime(t, 2*time.Second, []event{tc.e}, 0)
		realtimeWithTap = true
		tapped.Store(0)
		with := runRealtime(t, 2*time.Second, []event{tc.e}, 0)
		realtimeWithTap = false
		if with != without || tapped.Load() < 48000 {
			t.Errorf("%s: without the tap %+v, with it %+v (%d frames tapped)", tc.name, without, with, tapped.Load())
		}
	}
}

var (
	realtimeWithTap bool
	tapped          atomic.Int64 // frames tapRing's feeder took
)

// jdk finds a working Java compiler: JAVA_HOME, Android Studio's, or the PATH.
func jdk() string {
	for _, home := range []string{os.Getenv("JAVA_HOME"), "/Applications/Android Studio.app/Contents/jbr/Contents/Home"} {
		if home != "" && exec.Command(filepath.Join(home, "bin", "javac"), "-version").Run() == nil {
			return home
		}
	}
	if p, err := exec.LookPath("javac"); err == nil && exec.Command(p, "-version").Run() == nil {
		return filepath.Dir(filepath.Dir(p))
	}
	return ""
}

// The player's level rule, tested with plain Java (monitor/LevelTest.java):
// clocks 100 ppm fast and slow for ten simulated minutes, a pause, a burst,
// an underrun, and the 239- and 241-frame steps continuous at block edges.
func TestPlayerLevelRule(t *testing.T) {
	home := jdk()
	if home == "" {
		t.Skip("no Java compiler")
	}
	out := t.TempDir()
	if b, err := exec.Command(filepath.Join(home, "bin", "javac"), "-Xlint:all", "-Werror", "-d", out, "monitor/Level.java", "monitor/LevelTest.java").CombinedOutput(); err != nil {
		t.Fatalf("javac: %v\n%s", err, b)
	}
	b, err := exec.Command(filepath.Join(home, "bin", "java"), "-cp", out, "LevelTest").CombinedOutput()
	t.Logf("\n%s", b)
	if err != nil {
		t.Fatal(err)
	}
}

// The player builds against the Android SDK, twice to the same bytes.
func TestPlayerBuilds(t *testing.T) {
	if jdk() == "" {
		t.Skip("no Java compiler")
	}
	var sums [2][32]byte
	for i := range sums {
		out := t.TempDir()
		cmd := exec.Command("./monitor/build.sh", out)
		b, err := cmd.CombinedOutput()
		if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 3 {
			t.Skipf("no Android SDK: %s", b)
		}
		if err != nil {
			t.Fatalf("build: %v\n%s", err, b)
		}
		jar, err := os.ReadFile(filepath.Join(out, "pcm-monitor.jar"))
		must(t, err)
		if !bytes.Contains(jar, []byte("classes.dex")) {
			t.Fatal("no classes.dex in the jar")
		}
		sums[i] = sha256.Sum256(jar)
	}
	if sums[0] != sums[1] {
		t.Fatal("two builds differ")
	}
}

// pageHarness runs the status page's script in node with a stand-in for the
// few browser calls it makes, then the JavaScript in check.
const pageHarness = `
const els = {};
function el(id) {
  if (!els[id]) els[id] = {id, textContent: "", hidden: false, className: "", style: {}, children: [], value: "", disabled: false,
    replaceChildren(...c) { this.children = c; }, append(...c) { this.children.push(...c); }, querySelector() { return el(id + "-legend"); },
    select() {}, set onclick(f) { this._click = f; }, set href(v) { this._href = v; }};
  return els[id];
}
globalThis.document = {getElementById: el, createElement: tag => el("new-" + Math.random()), querySelector: () => null};
globalThis.location = {port: "47123"};
globalThis.navigator = {clipboard: {writeText: async () => {}}};
globalThis.getSelection = () => ({selectAllChildren() {}});
globalThis.setTimeout = () => {};
globalThis.confirm = () => true;
globalThis.fetch = async (url, opts) => { fetched.push([url, opts]); return {status: 200, ok: true, json: async () => SETTINGS, text: async () => ""}; };
const fetched = [];
`

// The page's script runs: the line for Play on this phone follows the
// status, and the switch posts the setting alone, as JSON with the token.
func TestStatusPageMonitor(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node")
	}
	page := string(statusPage)
	script := page[strings.Index(page, "<script>")+len("<script>") : strings.Index(page, "</script>")]
	status := func(monitor string) string {
		s := statusReport{Version: "x", Messages: []message{}}
		b, _ := json.Marshal(s)
		return strings.Replace(string(b), `"monitor":{`, `"monitor":`+monitor+`,"x":{`, 1)
	}
	settings := `{"gadget":"auto","adb":"auto","monitor":"off","running":{"gadget":"auto","adb":"auto","monitor":"off"},
		"offer":{"gadget":["auto","uac2","off"],"adb":["auto","keep","off"],"monitor":["off","on"]},"unchecked":[],"monitor_available":true,"monitor_reason":"","token":"T"}`
	check := `
(async () => {
  await new Promise(r => setImmediate(r));
  const out = [];
  for (const m of MONITORS) {
    show(Object.assign(JSON.parse(STATUS), {monitor: m}));
    out.push((el("monitor-row").hidden ? "hidden" : el("monitor").textContent) + " | " + el("monitor-dot").className);
    if (m.state === "playing") out.push(el("details").children.map(c => c.textContent).join("=").split("Play on this phone=")[1].split("=")[0]);
  }
  out.push(el("open")._href + " " + el("open48")._href + " " + el("address").textContent);
  await switchMonitor("on");
  const [url, opts] = fetched[fetched.length - 1];
  out.push(url + " " + opts.method + " " + opts.headers["Content-Type"] + " " + opts.body + " | " + el("monitor-state").textContent);
  console.log(out.join("\n"));
})().catch(e => { console.log("ERROR " + e.stack); process.exit(1); });
`
	monitors := `[
 {"wanted":false,"available":true,"state":"off","path":null,"level_ms":null,"target_ms":null,"delay_ms":null,"underruns":0,"fine_corrections":0,"coarse_corrections":0,"restarts":0,"dropped_ms":0,"last_error":""},
 {"wanted":true,"available":true,"state":"starting","path":null,"level_ms":null,"target_ms":null,"delay_ms":null,"underruns":0,"fine_corrections":0,"coarse_corrections":0,"restarts":0,"dropped_ms":0,"last_error":""},
 {"wanted":true,"available":true,"state":"playing","path":"fast","level_ms":10.4,"low_point_ms":6.2,"target_ms":6,"step_ms":4,"cushion_raises":0,"delay_ms":25.1,"underruns":1,"fine_corrections":3,"coarse_corrections":1,"restarts":0,"dropped_ms":0,"last_error":""},
 {"wanted":true,"available":false,"state":"unavailable","path":null,"level_ms":null,"target_ms":null,"delay_ms":null,"underruns":0,"fine_corrections":0,"coarse_corrections":0,"restarts":2,"dropped_ms":0,"last_error":"the player cannot open the audio output on this phone"}]`
	js := pageHarness + "const SETTINGS = " + settings + ";\nconst STATUS = " + strconv.Quote(status("null")) + ";\nconst MONITORS = " + monitors + ";\n" + script + check
	path := filepath.Join(t.TempDir(), "page.js")
	must(t, os.WriteFile(path, []byte(js), 0o600))
	out, err := exec.Command(node, path).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	want := []string{
		"hidden | dot ",
		"Starting to play on this phone… | dot ",
		"Also playing on this phone (fast path, heard after 25.1 ms) | dot ok",
		"playing, fast path, low point 6.2 ms for a cushion of 6 ms (raised 0 times), steps of 4 ms, heard after 25.1 ms, 1 underruns, 3 fine and 1 coarse corrections, 0 ms not taken in time, 0 restarts",
		"Play on this phone is not available on this phone: the player cannot open the audio output on this phone | dot warn",
		"pcmhttps://connect?v=1&scheme=http&port=47123 pcmhttps://connect?v=1&scheme=http&port=47123&rate=48000 http://127.0.0.1:47123/v1/pcm?rate=44100",
		`/v1/settings POST application/json {"monitor":"on","token":"T"} | On. The line at the top shows how it plays.`,
	}
	got := strings.Split(strings.TrimSpace(string(out)), "\n")
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A player that floods its stdout or stderr: the daemon reads at most 4 KiB a
// second from each, so its own time stays small (it runs at real-time
// priority on the phone), and after three seconds at that limit the player
// is stopped and counts as failed, with the back-off before the next one.
func TestMonitorPlayerFlood(t *testing.T) {
	quietLog(t)
	for _, mode := range []string{"floodout", "flooderr"} {
		dir, jar := fakePlayer(t, mode)
		c := defaults()
		c.monitor, c.monitorJar = "on", jar
		base, mon, _, stop := startDaemon(t, c)
		until(t, 5*time.Second, mode+": the player runs", func() bool { return mon.running() != 0 })
		var before syscall.Rusage
		syscall.Getrusage(syscall.RUSAGE_SELF, &before)
		began := time.Now()
		time.Sleep(2500 * time.Millisecond)
		var after syscall.Rusage
		syscall.Getrusage(syscall.RUSAGE_SELF, &after)
		used := time.Duration(after.Utime.Nano()+after.Stime.Nano()-before.Utime.Nano()-before.Stime.Nano()) * time.Nanosecond
		share := float64(used) / float64(time.Since(began))
		until(t, 10*time.Second, mode+": stopped and started again", func() bool { return len(starts(dir)) >= 2 })
		st := getStatus(t, base).Monitor
		stop()
		allGone(t, dir, 3*time.Second)
		if share > 0.25 || !strings.Contains(st.LastError, "wrote far more") || st.Restarts < 1 {
			t.Errorf("%s: the daemon used %.0f%% of a core; status %+v", mode, 100*share, st)
		}
		t.Logf("%s: the daemon used %.1f%% of a core while the player flooded", mode, 100*share)
	}
}

// NaN and infinite numbers in the player's line never reach the JSON: the
// status answers in full, and so does the report's Status line.
func TestMonitorNonFiniteNumbers(t *testing.T) {
	quietLog(t)
	_, jar := fakePlayer(t, "nan")
	c := defaults()
	c.monitor, c.monitorJar = "on", jar
	c.configFile = filepath.Join(t.TempDir(), "config")
	base, _, _, stop := startDaemon(t, c)
	defer stop()
	until(t, 5*time.Second, "playing", func() bool { return getStatus(t, base).Monitor.State == "playing" })
	res, err := http.Get(base + "/v1/status")
	must(t, err)
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	var s statusReport
	if res.StatusCode != 200 || json.Unmarshal(b, &s) != nil || s.Monitor.LevelMS == nil || *s.Monitor.LevelMS != 0 || s.Monitor.LowPointMS != nil ||
		s.Monitor.DelayMS != nil || s.Monitor.StepMS == nil || *s.Monitor.StepMS != 4 {
		t.Fatalf("%d %s", res.StatusCode, b)
	}
	res, err = http.Get(base + "/v1/report")
	must(t, err)
	b, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if !strings.Contains(string(b), "Status: {\"version\"") {
		t.Fatalf("report:\n%s", b)
	}
	if _, ok := parsePlayerLine("path=fast level_ms=NaN"); !ok {
		t.Fatal("a line with NaN lost its path")
	}
}

// Switches posted at once, eight at a time: after every round the config
// file and the running switch agree (0.5.0 disagreed in 29 of 200 rounds).
func TestMonitorSettingsAtOnce(t *testing.T) {
	quietLog(t)
	path := filepath.Join(t.TempDir(), "config")
	must(t, os.WriteFile(path, []byte(handWritten), 0o600))
	set := newSettingsSource(path, "uac2", "off", func() {})
	set.started = time.Time{}
	jar := filepath.Join(t.TempDir(), "p.jar")
	must(t, os.WriteFile(jar, nil, 0o600))
	set.monitor = newMonitor(newRing(1920), jar, 48000, false)
	for round := range 100 {
		var wg sync.WaitGroup
		for i := range 8 {
			v := []string{"off", "on"}[(i+round)%2]
			wg.Add(1)
			go func() {
				defer wg.Done()
				req := httptest.NewRequest("POST", "http://127.0.0.1/v1/settings", strings.NewReader(`{"monitor":"`+v+`","token":"`+set.token+`"}`))
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				set.change(w, req)
				if w.Code != 200 {
					t.Errorf("%d %s", w.Code, w.Body)
				}
			}()
		}
		wg.Wait()
		text, _ := os.ReadFile(path)
		if file := parseConfig(string(text)).monitor; (file == "on") != set.monitor.wanted.Load() {
			t.Fatalf("round %d: the file says %s, the switch is %t", round, file, set.monitor.wanted.Load())
		}
	}
}

// Stopping closes the player's stdin, and that alone ends it: a player that
// ignores SIGTERM and ends only at the end of its stdin is gone before the
// SIGTERM step would come.
func TestMonitorStopClosesStdin(t *testing.T) {
	quietLog(t)
	dir, jar := fakePlayer(t, "eofonly")
	c := defaults()
	c.monitor, c.monitorJar = "on", jar
	_, mon, _, stop := startDaemon(t, c)
	until(t, 5*time.Second, "the player runs", func() bool { return mon.running() != 0 && len(playerPIDs(dir)) == 1 })
	pid := playerPIDs(dir)[0]
	began := time.Now()
	stop()
	took := time.Since(began)
	if _, err := os.Stat(filepath.Join(dir, "eof-"+strconv.Itoa(pid))); err != nil || took >= monitorTimes.eofWait {
		t.Fatalf("the player did not end at the end of its stdin (%v), or the stop took %v (SIGTERM after %v)", err, took, monitorTimes.eofWait)
	}
	allGone(t, dir, time.Second)
}

// Two starts are at least the minimum gap apart, also when each player ends
// at once and the back-off is shorter.
func TestMonitorMinimumGap(t *testing.T) {
	quietLog(t)
	dir, jar := fakePlayer(t, "exit1")
	monitorTimes.minGap, monitorTimes.backoff, monitorTimes.maxBackoff, monitorTimes.instant = 400*time.Millisecond, time.Millisecond, time.Millisecond, time.Nanosecond
	c := defaults()
	c.monitor, c.monitorJar = "on", jar
	_, _, _, stop := startDaemon(t, c)
	defer stop()
	until(t, 10*time.Second, "five starts", func() bool { return len(starts(dir)) >= 5 })
	s := starts(dir)
	for i := 1; i < len(s); i++ {
		if gap := s[i].Sub(s[i-1]); gap < 380*time.Millisecond {
			t.Fatalf("starts %d and %d %v apart; the minimum is 400 ms", i-1, i, gap)
		}
	}
}

// put returns at once whatever the feeder does: with nobody taking (a feeder
// held up) and with a feeder taking all the time. Puts come spaced, as
// periods do, and nine in ten must take under 200 us (they take a few); a
// sleep of a millisecond inside the tap's lock, in put or in take, fails it.
func TestMonitorTapPutNeverWaits(t *testing.T) {
	var dropped atomic.Uint64
	period := make([]frame, 240)
	for _, taking := range []bool{false, true} {
		tap := newMonitorTap(2400, &dropped)
		quit := make(chan struct{})
		var wg sync.WaitGroup
		if taking {
			wg.Add(1)
			go func() {
				defer wg.Done()
				buf := make([]frame, 2400)
				for {
					select {
					case <-quit:
						return
					default:
						tap.take(buf)
					}
				}
			}()
		}
		took := make([]time.Duration, 0, 400)
		for range 400 {
			t0 := time.Now()
			tap.put(period)
			took = append(took, time.Since(t0))
			time.Sleep(200 * time.Microsecond)
		}
		close(quit)
		wg.Wait()
		slices.Sort(took)
		if p90 := took[len(took)*9/10]; p90 > 200*time.Microsecond {
			t.Fatalf("taking %t: nine in ten puts took up to %v, the longest %v", taking, p90, took[len(took)-1])
		}
	}
}

// The sound the player does not take counts only once it has printed its
// first line: the Java runtime's start is not "not keeping up".
func TestMonitorDropsCountOnceUp(t *testing.T) {
	quietLog(t)
	_, jar := fakePlayer(t, "slowstart")
	c := defaults()
	c.monitor, c.monitorJar = "on", jar
	base, mon, _, stop := startDaemon(t, c)
	defer stop()
	until(t, 5*time.Second, "playing", func() bool { return getStatus(t, base).Monitor.State == "playing" })
	time.Sleep(time.Second)
	if st := getStatus(t, base).Monitor; st.DroppedMS > 100 || mon.sent.Load() < 24000 {
		t.Fatalf("%v ms counted as dropped after a start of a second, %d frames sent", st.DroppedMS, mon.sent.Load())
	}
}

// A child's free text reaches the status, the log and the report as one
// short line of printable ASCII.
func TestMonitorPlayerTextIsOneLine(t *testing.T) {
	quietLog(t)
	if got := oneLine("a\x1b[31mb\tc\u00e9\n" + strings.Repeat("z", 300)); strings.ContainsAny(got, "\x1b\t\n") || len(got) > 163 || !strings.HasPrefix(got, "a?[31mb?c??") {
		t.Fatalf("%q", got)
	}
	_, jar := fakePlayer(t, "dirty")
	c := defaults()
	c.monitor, c.monitorJar = "on", jar
	base, _, _, stop := startDaemon(t, c)
	defer stop()
	until(t, 10*time.Second, "not available", func() bool { return getStatus(t, base).Monitor.State == "unavailable" })
	e := getStatus(t, base).Monitor.LastError
	for _, r := range e {
		if r < 0x20 || r > 0x7e {
			t.Fatalf("last_error has %q: %q", r, e)
		}
	}
	if len(e) > 300 || !strings.Contains(e, "cannot open the audio output") {
		t.Fatalf("last_error %d bytes: %q", len(e), e)
	}
}

// A child that starts after its caller gave up waiting (the child starter
// was late) is killed and reaped; one that started just in time is handed
// over.
func TestStartViaLateStart(t *testing.T) {
	ran := make(chan error, 1)
	late := func(job func() error) error {
		go func() { time.Sleep(100 * time.Millisecond); ran <- job() }()
		return errors.New("starting a child process did not finish")
	}
	cmd := exec.Command("sleep", "30")
	if err := startVia(late, cmd, nil); err == nil {
		t.Fatal("a start the caller gave up on reported success")
	}
	if err := <-ran; !errors.Is(err, errLateStart) {
		t.Fatalf("the late start: %v", err)
	}
	pid := cmd.Process.Pid
	until(t, 3*time.Second, "the late child is gone", func() bool { return gone(pid) })

	var done atomic.Bool
	justInTime := func(job func() error) error {
		job() // started, then the caller's deadline passes
		done.Store(true)
		return errors.New("starting a child process did not finish")
	}
	cmd = exec.Command("sleep", "30")
	if err := startVia(justInTime, cmd, nil); err != nil || !done.Load() {
		t.Fatalf("a child started before the deadline was not handed over: %v", err)
	}
	defer cmd.Wait()
	defer cmd.Process.Kill()
	if gone(cmd.Process.Pid) {
		t.Fatal("the handed-over child was stopped")
	}
}

// With the Settings card on the page, the adb message points to its switch.
func TestADBMessageNamesTheSwitch(t *testing.T) {
	p := newFakePhone(t, "uac2")
	g := p.manager("auto", "auto")
	g.setup()
	untilApplied(t, g, time.Now())
	for _, card := range []bool{false, true} {
		r := newRing(1920)
		s := &statusSource{started: time.Now(), ring: r, gadget: g, usb: &usbObserver{env: p.env}, pick: newCardPicker(), rate: 48000, settings: card}
		s.usb.refresh(time.Now())
		var text string
		for _, m := range s.report(time.Now()).Messages {
			if m.Code == "adb_on" {
				text = m.Text
			}
		}
		if names := strings.Contains(text, `"adb, the developer connection, on the cable" to Never under Settings below`); text == "" || names != card {
			t.Errorf("Settings card %t: %q", card, text)
		}
	}
}

// The real-time limit's alarm, in this order: the line on stderr, the line
// in the log (once, before anything waits), the look at the threads over its
// window, the clean stop, the log put on disk, then the goroutines, once the
// stop is through, or the grace after the stop began when the stop is slow;
// never before. The look's window and the grace come from the limit: a fifth
// and a half of it, at most 100 ms each.
func TestRealtimeAlarm(t *testing.T) {
	for limit, want := range map[time.Duration][2]time.Duration{
		100 * time.Millisecond: {20 * time.Millisecond, 50 * time.Millisecond},
		500 * time.Millisecond: {100 * time.Millisecond, 100 * time.Millisecond},
		time.Second:            {100 * time.Millisecond, 100 * time.Millisecond},
	} {
		if w, g := alarmTimes(limit); w != want[0] || g != want[1] {
			t.Fatalf("limit %v: window %v, grace %v", limit, w, g)
		}
	}
	var mu sync.Mutex
	var events []string
	var stopAt time.Time
	note := func(e string) { mu.Lock(); events = append(events, e); mu.Unlock() }
	f, err := openLogFile(filepath.Join(t.TempDir(), "pcm-bridge.log"), 1<<20, false)
	must(t, err)
	f.mu.Lock()
	f.sync = func(*os.File) error { note("sync"); return nil }
	f.mu.Unlock()
	openLog.Store(f)
	savedOut, savedFlags := log.Writer(), log.Flags()
	log.SetOutput(writerFunc(func(p []byte) { note("log:" + strings.TrimSpace(string(p))) }))
	log.SetFlags(0)
	t.Cleanup(func() { openLog.Store(nil); f.Close(); log.SetOutput(savedOut); log.SetFlags(savedFlags) })
	var out bytes.Buffer
	stderr := writerFunc(func(p []byte) {
		mu.Lock()
		out.Write(p)
		mu.Unlock()
		switch s := string(p); {
		case strings.HasSuffix(s, "stopping\n"):
			note("stderr:line")
		case strings.HasPrefix(s, "goroutines when"):
			note("stderr:dump")
		case strings.HasPrefix(s, "threads by processor time in "):
			note("stderr:threads")
		case strings.HasPrefix(s, "kernel stack of thread 101:\n[<0>] snd_pcm_lib_read"):
			note("stderr:stack")
		}
	})
	fakeTasks(t, map[string]string{"101": "100 (pcm-bridge) R", "102": "101 (pcm-bridge) S"})
	line := "log:a real-time thread ran for 500ms without pausing; stopping"
	want := []string{"stderr:line", line, "stderr:threads", "stderr:stack", "stop", "sync", "stopped", "stderr:dump"}
	// A slow stop (300 ms): the dump comes the grace after the stop began,
	// before the stop's end; a quicker one: the dump after it.
	for _, tc := range []struct {
		window, grace, stopTakes time.Duration
		order                    []string
		least, most              time.Duration // from the stop's start to the dump
	}{
		{100 * time.Millisecond, 100 * time.Millisecond, 300 * time.Millisecond, []string{"stderr:line", line, "stderr:threads", "stderr:stack", "stop", "sync", "stderr:dump"}, 95 * time.Millisecond, 280 * time.Millisecond},
		{100 * time.Millisecond, 100 * time.Millisecond, 40 * time.Millisecond, want, 35 * time.Millisecond, 95 * time.Millisecond},
		{20 * time.Millisecond, 50 * time.Millisecond, 300 * time.Millisecond, []string{"stderr:line", line, "stderr:threads", "stderr:stack", "stop", "sync", "stderr:dump"}, 45 * time.Millisecond, 200 * time.Millisecond},
	} {
		events, out = nil, bytes.Buffer{}
		stopped, done := make(chan struct{}), make(chan struct{})
		start := time.Now()
		var dumped time.Duration
		realtimeAlarmDone := make(chan struct{})
		go func() {
			realtimeAlarm("a real-time thread ran for 500ms without pausing; stopping", stderr, tc.window, tc.grace, func() {
				note("stop")
				mu.Lock()
				stopAt = time.Now()
				mu.Unlock()
				go func() { time.Sleep(tc.stopTakes); note("stopped"); close(stopped) }()
			}, stopped, done)
			mu.Lock()
			dumped = time.Since(stopAt)
			mu.Unlock()
			close(realtimeAlarmDone)
		}()
		<-done
		<-realtimeAlarmDone
		<-stopped
		until(t, time.Second, "the sync", func() bool { mu.Lock(); defer mu.Unlock(); return slices.Contains(events, "sync") })
		mu.Lock()
		got := slices.Clone(events)
		text := out.String()
		looked := stopAt.Sub(start)
		mu.Unlock()
		if tc.stopTakes > tc.grace { // the stop's end comes after the dump
			got = slices.DeleteFunc(got, func(e string) bool { return e == "stopped" })
		}
		// The sync runs on its own goroutine, started after the stop: it is
		// there, after the stop, and the rest keeps its order.
		syncAt := slices.Index(got, "sync")
		if syncAt < slices.Index(got, "stop") {
			t.Errorf("the sync before the stop: %q", got)
		}
		got = slices.DeleteFunc(got, func(e string) bool { return e == "sync" })
		tc.order = slices.DeleteFunc(slices.Clone(tc.order), func(e string) bool { return e == "sync" })
		if strings.Join(got, ", ") != strings.Join(tc.order, ", ") || !strings.Contains(text, "TestRealtimeAlarm") ||
			!strings.Contains(text, fmt.Sprintf("threads by processor time in %v:", tc.window)) ||
			dumped < tc.least || dumped > tc.most || looked < tc.window || looked > tc.window+60*time.Millisecond {
			t.Errorf("window %v, stop taking %v: events %q, the stop %v after the alarm, the dump %v after the stop; want %q", tc.window, tc.stopTakes, got, looked, dumped, tc.order)
		}
	}
}

// main's exit block: 0 for a clean stop; 75 after a settings change, which
// service.sh restarts at once on, with the reason logged once; 1 for the
// real-time limit as soon as the alarm is through, or after a second at the
// most, without a second log line; 1 with the error logged once otherwise.
func TestExitCode(t *testing.T) {
	var mu sync.Mutex
	var lines []string
	savedOut, savedFlags := log.Writer(), log.Flags()
	log.SetOutput(writerFunc(func(p []byte) { mu.Lock(); lines = append(lines, strings.TrimSpace(string(p))); mu.Unlock() }))
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(savedOut); log.SetFlags(savedFlags) })
	if alarmWait != time.Second || restartCode != 75 {
		t.Fatalf("wait %v, restart code %d", alarmWait, restartCode)
	}
	never := make(chan struct{})
	closed := make(chan struct{})
	close(closed)
	soon := make(chan struct{})
	time.AfterFunc(150*time.Millisecond, func() { close(soon) })
	rt := fmt.Errorf("a real-time thread ran for 500ms: %w", errRealtimeLimit)
	for _, tc := range []struct {
		err         error
		alarmed     chan struct{}
		code        int
		logged      string
		least, most time.Duration
	}{
		{nil, never, 0, "", 0, 50 * time.Millisecond},
		{errRestart, never, 75, errRestart.Error(), 0, 50 * time.Millisecond},
		{rt, closed, 1, "", 0, 50 * time.Millisecond},
		{rt, soon, 1, "", 140 * time.Millisecond, 400 * time.Millisecond},
		{rt, never, 1, "", 990 * time.Millisecond, 1500 * time.Millisecond},
		{errors.New("listen: address in use"), never, 1, "listen: address in use", 0, 50 * time.Millisecond},
	} {
		lines = nil
		start := time.Now()
		code := exitCode(tc.err, tc.alarmed)
		took := time.Since(start)
		mu.Lock()
		got := strings.Join(lines, "|")
		mu.Unlock()
		if code != tc.code || got != tc.logged || took < tc.least || took > tc.most {
			t.Errorf("%v: code %d, logged %q, after %v; want %d, %q, %v to %v", tc.err, code, got, took, tc.code, tc.logged, tc.least, tc.most)
		}
	}
}

// fakeTasks points procSelf at a fake /proc/self with the threads given
// (tid: "utime stime (name) state", in ticks of 10 ms), in SCHED_FIFO at 10,
// and a kernel stack for the first.
func fakeTasks(t *testing.T, tasks map[string]string) {
	dir := t.TempDir()
	saved := procSelf
	procSelf = dir
	t.Cleanup(func() { procSelf = saved })
	first := ""
	for tid, line := range tasks {
		writeFakeTask(t, filepath.Join(dir, "task", tid), tid, line)
		if first == "" || tid < first {
			first = tid
		}
	}
	must(t, os.WriteFile(filepath.Join(dir, "task", first, "stack"), []byte("[<0>] snd_pcm_lib_read+0x1c/0x40\n"), 0o600))
}

// writeFakeTask writes base/stat for a thread: "utime stime (name) state",
// or "utime (name) state" with no system time.
func writeFakeTask(t *testing.T, base, tid, line string) {
	t.Helper()
	utime, rest, _ := strings.Cut(line, " ")
	stime := "0"
	if !strings.HasPrefix(rest, "(") {
		stime, rest, _ = strings.Cut(rest, " ")
	}
	must(t, os.MkdirAll(base, 0o700))
	// pid (comm) state, then fields 4 to 41: utime and stime (14, 15),
	// rt_priority and policy (40, 41).
	f := make([]string, 38)
	for i := range f {
		f[i] = "0"
	}
	f[10], f[11], f[36], f[37] = utime, stime, "10", "1"
	must(t, os.WriteFile(filepath.Join(base, "stat"), []byte(tid+" "+rest+" "+strings.Join(f, " ")+"\n"), 0o600))
}

// The alarm's look at the threads: run time from schedstat (ns) or from
// user and system time (ticks of 10 ms), kept apart; names with spaces and
// brackets; the scheduling. The report: the three that used the most in the
// window first, each with its user and system time, wchan and sched (1 KiB
// at most); the kernel stack of the busiest one, whichever it is in the
// list, 2 KiB at most. Nothing off Linux.
func TestThreadLook(t *testing.T) {
	fakeTasks(t, map[string]string{"7": "200 50 (a (b) c) R", "8": "3 (pcm-bridge) S"})
	must(t, os.WriteFile(filepath.Join(procSelf, "task", "8", "schedstat"), []byte("123456789 0 5\n"), 0o600))
	th := readThreads(procSelf)
	if len(th) != 2 || th[0].tid != "7" || th[0].name != "a (b) c" || th[0].state != "R" || th[0].sched != "FIFO 10" ||
		th[0].run != 2500*time.Millisecond || th[0].user != 2000*time.Millisecond || th[0].system != 500*time.Millisecond ||
		th[1].run != 123456789*time.Nanosecond || th[1].user != 30*time.Millisecond {
		t.Fatalf("%+v", th)
	}

	dir := t.TempDir()
	for _, tid := range []string{"1", "2", "3", "4", "5"} {
		writeFakeTask(t, filepath.Join(dir, "task", tid), tid, "0 (x) S")
	}
	must(t, os.WriteFile(filepath.Join(dir, "task", "4", "wchan"), []byte("do_epoll_wait"), 0o600))
	must(t, os.WriteFile(filepath.Join(dir, "task", "4", "sched"), []byte("x (4, #threads: 5)\nse.sum_exec_runtime : 920.5\n"+strings.Repeat("Q", 2000)), 0o600))
	must(t, os.WriteFile(filepath.Join(dir, "task", "1", "stack"), []byte("[<0>] not this one\n"), 0o600))
	must(t, os.WriteFile(filepath.Join(dir, "task", "4", "stack"), []byte("[<0>] snd_pcm_lib_read+0x1c/0x40\n"+strings.Repeat("z", 5000)), 0o600))
	ms := time.Millisecond
	before := []threadTime{{tid: "1", run: 50 * ms}, {tid: "4", run: 900 * ms, user: 800 * ms, system: 100 * ms}, {tid: "2"}, {tid: "3"}}
	after := []threadTime{{tid: "1", name: "x", state: "S", sched: "OTHER", run: 51 * ms}, {tid: "4", name: "x", state: "R", sched: "FIFO 10", run: 990 * ms, user: 870 * ms, system: 120 * ms},
		{tid: "2"}, {tid: "3", run: 2 * ms}, {tid: "5", run: 5 * ms}}
	var b bytes.Buffer
	threadReport(&b, dir, before, after, 100*ms)
	text := b.String()
	lines := strings.Split(text, "\n")
	stack := text[strings.Index(text, "kernel stack of thread 4:\n")+len("kernel stack of thread 4:\n"):]
	if lines[0] != "threads by processor time in 100ms:" ||
		lines[1] != "thread 4 (x) R, FIFO 10: 90.0 ms (user 70 ms, system 20 ms), wchan do_epoll_wait" ||
		lines[2] != "x (4, #threads: 5)" || !strings.Contains(text, "thread 5 () , : 5.0 ms (user 0 ms, system 0 ms), wchan \n") ||
		strings.Count(text, "Q") != 1024-len("x (4, #threads: 5)\nse.sum_exec_runtime : 920.5\n") ||
		!strings.HasPrefix(stack, "[<0>] snd_pcm_lib_read") || len(strings.TrimSuffix(stack, "\n")) != 2048 || strings.Contains(text, "not this one") {
		t.Fatalf("%.600q", text)
	}

	procSelf = filepath.Join(t.TempDir(), "none")
	b.Reset()
	threadLook(&b, 20*time.Millisecond)
	if readThreads(procSelf) != nil || b.Len() != 0 {
		t.Fatal("a look without /proc wrote", b.String())
	}
}

// writerFunc is an io.Writer that hands each write to a function.
type writerFunc func([]byte)

func (w writerFunc) Write(p []byte) (int, error) { w(p); return len(p), nil }

// endless is a player that writes as fast as it can.
type endless struct{ n atomic.Int64 }

func (e *endless) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'x'
	}
	e.n.Add(int64(len(p)))
	return len(p), nil
}

// The reader's limit itself: 4 KiB a second, a wait for the rest of each
// second at the limit, and after three such seconds the flood call. An
// endless writer gets exactly three seconds' worth read, in about two.
func TestReadLimitedBudget(t *testing.T) {
	if playerOutputBudget != 4096 || floodSeconds != 3 {
		t.Fatalf("budget %d, flood after %d s", playerOutputBudget, floodSeconds)
	}
	src := &endless{}
	var flooded atomic.Bool
	began := time.Now()
	readLimited(src, func(string) {}, playerOutputBudget, func() { flooded.Store(true) })
	took := time.Since(began)
	if got := src.n.Load(); got != 3*4096 || !flooded.Load() || took < 1900*time.Millisecond || took > 3*time.Second {
		t.Fatalf("read %d bytes in %v, flood %t; want %d in about 2 s", got, took, flooded.Load(), 3*4096)
	}
}

// An answer that cannot be encoded is a 500 with a reason, never an empty
// 200: a player's NaN that got past the parser stands in for it here.
func TestStatusEncodeErrorIs500(t *testing.T) {
	r := newRing(1920)
	m := newMonitor(r, "", 48000, true)
	m.stats = &playerStats{path: "fast", levelMS: math.NaN()}
	st := &statusSource{started: time.Now(), ring: r, rate: 48000, pick: newCardPicker(), monitor: m}
	s := &site{pcm: http.NotFoundHandler(), status: st}
	req := httptest.NewRequest("GET", "http://127.0.0.1/v1/status", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != 500 || !strings.Contains(w.Body.String(), "could not be encoded") {
		t.Fatalf("%d %q", w.Code, w.Body.String())
	}
	rep := &reportSource{env: gadgetEnv{props: func() map[string]string { return nil }}, asound: t.TempDir()}
	if text := string(rep.text(st, time.Now())); !strings.Contains(text, "Status: could not be encoded") {
		t.Fatalf("report:\n%s", text)
	}
}

// A settings file that can be read but not written is a 500, for the switch
// alone and for the two settings that restart; nothing is switched, nothing
// restarts. (A directory without write permission; root ignores that, so the
// test skips there.)
func TestSettingsWriteFailureIs500(t *testing.T) {
	quietLog(t)
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "config")
	must(t, os.WriteFile(path, []byte(handWritten), 0o600))
	must(t, os.Chmod(dir, 0o500))
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	var restarts atomic.Int32
	set := newSettingsSource(path, "uac2", "off", func() { restarts.Add(1) })
	set.started = time.Time{}
	set.caps = func() (*bool, *bool) { yes := true; return &yes, &yes }
	set.monitor = newMonitor(newRing(1920), "", 48000, false)
	for _, body := range []string{`{"monitor":"on"`, `{"gadget":"auto","adb":"keep"`} {
		req := httptest.NewRequest("POST", "http://127.0.0.1/v1/settings", strings.NewReader(body+`,"token":"`+set.token+`"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		set.change(w, req)
		if w.Code != 500 || !strings.Contains(w.Body.String(), "cannot save the settings") {
			t.Errorf("%s: %d %q", body, w.Code, w.Body.String())
		}
	}
	time.Sleep(200 * time.Millisecond)
	if set.monitor.wanted.Load() || restarts.Load() != 0 {
		t.Fatalf("switched %t, %d restarts after failed writes", set.monitor.wanted.Load(), restarts.Load())
	}
}

// A caller that joins a getprop call already out waits only until that
// call's own deadline, not a fresh one of its own.
func TestBoundedPropsJoinerDeadline(t *testing.T) {
	quietLog(t)
	release := make(chan struct{})
	defer close(release)
	props := boundedProps(func() map[string]string { <-release; return map[string]string{"a": "b"} }, 300*time.Millisecond)
	first := make(chan time.Duration, 1)
	began := time.Now()
	go func() { props(); first <- time.Since(began) }()
	time.Sleep(150 * time.Millisecond)
	joined := time.Now()
	if m := props(); m != nil {
		t.Fatal(m)
	}
	waited := time.Since(joined)
	if waited > 250*time.Millisecond || waited < 100*time.Millisecond {
		t.Fatalf("the joiner waited %v; the call's deadline was 150 ms away", waited)
	}
	if d := <-first; d < 250*time.Millisecond || d > 500*time.Millisecond {
		t.Fatalf("the first caller waited %v, want its 300 ms", d)
	}
}

// The reason for a flood names the flood alone, not "could not start".
func TestDescribeFlood(t *testing.T) {
	m := newMonitor(newRing(1920), "", 48000, false)
	if got := m.describe(errFlood); got != errFlood.Error() {
		t.Fatalf("%q", got)
	}
}
