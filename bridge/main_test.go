package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The order in raise: the limit first, then the priority; no limit call at
// all with -rt-limit 0; the limit lifted again if the priority fails.
func TestRaiseOrder(t *testing.T) {
	out := quietLog(t)
	var calls []string
	failLimit, failRealtime, stillRealtime, failClear := false, false, false, false
	saved := []any{setRTLimit, clearRTLimit, setRealtime}
	t.Cleanup(func() {
		setRTLimit = saved[0].(func(time.Duration) error)
		clearRTLimit = saved[1].(func() error)
		setRealtime = saved[2].(func(int) error)
	})
	setRTLimit = func(d time.Duration) error {
		calls = append(calls, "limit "+d.String())
		if failLimit {
			return errors.New("no")
		}
		return nil
	}
	clearRTLimit = func() error {
		calls = append(calls, "clear")
		if failClear {
			return errors.New("refused")
		}
		return nil
	}
	setRealtime = func(p int) error {
		calls = append(calls, "realtime")
		switch {
		case stillRealtime:
			return fmt.Errorf("no: %w", errStillRealtime)
		case failRealtime:
			return errors.New("no")
		}
		return nil
	}
	for _, tc := range []struct {
		name              string
		kind              string
		priority          int
		limit             time.Duration
		failLimit, failRT bool
		still, failClear  bool
		want              []string
		line              string
	}{
		{"default", "alsa", 10, 500 * time.Millisecond, false, false, false, false, []string{"limit 500ms", "realtime"}, "real-time scheduling for every thread: priority 10, stopped if a thread runs 500ms"},
		{"no limit", "alsa", 10, 0, false, false, false, false, []string{"realtime"}, "real-time scheduling for every thread: priority 10, no limit"},
		{"priority fails", "alsa", 10, 500 * time.Millisecond, false, true, false, false, []string{"limit 500ms", "realtime", "clear"}, "normal scheduling for every thread, real-time priority not set: no"},
		{"limit not lifted", "alsa", 10, 500 * time.Millisecond, false, true, false, true, []string{"limit 500ms", "realtime", "clear"}, "the real-time limit stays set, which does nothing at normal priority: refused"},
		{"roll-back fails", "alsa", 10, 500 * time.Millisecond, false, false, true, false, []string{"limit 500ms", "realtime"}, "some threads may still have it; the limit stays"},
		{"limit fails", "alsa", 10, 500 * time.Millisecond, true, false, false, false, []string{"limit 500ms"}, "normal scheduling for every thread: the real-time limit could not be set"},
		{"priority 0", "alsa", 0, 500 * time.Millisecond, false, false, false, false, nil, ""},
		{"tone", "tone", 10, 500 * time.Millisecond, false, false, false, false, nil, ""},
	} {
		calls, failLimit, failRealtime, stillRealtime, failClear = nil, tc.failLimit, tc.failRT, tc.still, tc.failClear
		out.Reset()
		c := defaults()
		c.kind, c.rtPriority, c.rtLimit = tc.kind, tc.priority, tc.limit
		c.raise()
		if !slices.Equal(calls, tc.want) || !strings.Contains(out.String(), tc.line) {
			t.Errorf("%s: calls %v, log %q", tc.name, calls, out.String())
		}
	}
}

// Runs main() in a child process of the test binary; the arguments come in
// PCM_BRIDGE_MAIN, since the test binary's own flags are parsed first.
func TestMainHelper(t *testing.T) {
	args := os.Getenv("PCM_BRIDGE_MAIN")
	if args == "" {
		t.Skip("runs only as a child of TestMainSignals")
	}
	os.Args = append([]string{"pcm-bridge"}, strings.Fields(args)...)
	flag.CommandLine = flag.NewFlagSet("pcm-bridge", flag.ExitOnError)
	if dir := os.Getenv("PCM_BRIDGE_FAKE_MONITOR"); dir != "" {
		useFakePlayer(dir)
	}
	if os.Getenv("PCM_BRIDGE_NO_COOLDOWN") != "" {
		settingsCooldown = 0
	}
	if d, err := time.ParseDuration(os.Getenv("PCM_BRIDGE_DUMP_GRACE")); err == nil {
		alarmTimesFor = func(limit time.Duration) (time.Duration, time.Duration) {
			window, _ := alarmTimes(limit)
			return window, d
		}
	}
	if dir := os.Getenv("PCM_BRIDGE_FAKE_PROC"); dir != "" {
		procSelf = dir
	}
	watchSpinForTest = os.Getenv("PCM_BRIDGE_WATCH_SPIN") != ""
	// A goroutine that spins without pausing, for the real-time limit's
	// test on the phone.
	if after, err := time.ParseDuration(os.Getenv("PCM_BRIDGE_SPIN_AFTER")); err == nil {
		go func() {
			time.Sleep(after)
			for {
			}
		}()
	}
	main()
	os.Exit(0)
}

// The real main after a settings change: exit status 75, which service.sh
// restarts the bridge at once on, and the reason in the log once.
func TestMainExitsForRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	must(t, os.WriteFile(path, []byte("ADB=off\n"), 0o600))
	l, err := listen("127.0.0.1:0")
	must(t, err)
	addr := l.Addr().String()
	l.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestMainHelper$")
	cmd.Env = append(os.Environ(), "PCM_BRIDGE_MAIN=-source tone -gadget off -config "+path+" -listen "+addr, "PCM_BRIDGE_NO_COOLDOWN=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	must(t, cmd.Start())
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	defer cmd.Process.Kill()
	s := &settingsServer{base: "http://" + addr, path: path}
	var r settingsReport
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if res, err := http.Get(s.base + "/v1/settings"); err == nil {
			json.NewDecoder(res.Body).Decode(&r)
			res.Body.Close()
			if res.StatusCode == 200 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no settings: %s", stderr.String())
		}
	}
	if got := s.post(t, `{"gadget":"uac2","adb":"auto","token":"`+r.Token+`"}`, "application/json", ""); got != 202 {
		t.Fatalf("change: %d", got)
	}
	select {
	case err = <-waited:
	case <-time.After(15 * time.Second):
		t.Fatal("the daemon did not stop after the change")
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 75 || strings.Count(stderr.String(), errRestart.Error()) != 1 {
		t.Fatalf("ended with %v; log:\n%s", err, stderr.String())
	}
}

// -periods and -ring-ms given on the command line win over the derived values.
func TestMainBufferFlags(t *testing.T) {
	for args, want := range map[string]string{
		"-source alsa":                        "buffer: 16 periods, ring 100 ms (derived from 64 requests)",
		"-source alsa -gadget-requests 16":    "buffer: 4 periods, ring 40 ms (derived from 16 requests)",
		"-source alsa -periods 6 -ring-ms 70": "buffer: 6 periods, ring 70 ms (given)",
		"-source alsa -ring-ms 120":           "buffer: 16 periods, ring 120 ms (given)",
		"-source alsa -periods 8":             "buffer: 8 periods, ring 60 ms (given)",
	} {
		log, code := runMain(t, args, syscall.SIGTERM)
		if code != 0 || !strings.Contains(log, want) {
			t.Errorf("%s: exit %d, want %q in:\n%s", args, code, want, log)
		}
	}
}

// runMain starts main in a child process, signals it once it serves, and
// returns its log and exit status.
func runMain(t *testing.T, args string, sig syscall.Signal) (string, int) {
	t.Helper()
	l, err := listen("127.0.0.1:0")
	must(t, err)
	addr := l.Addr().String()
	l.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestMainHelper$")
	cmd.Env = append(os.Environ(), "PCM_BRIDGE_MAIN="+args+" -listen "+addr)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	must(t, cmd.Start())
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if res, err := http.Head("http://" + addr + "/v1/pcm"); err == nil {
			res.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			cmd.Process.Kill()
			cmd.Wait()
			t.Fatalf("%s: the daemon did not start: %s", args, stderr.String())
		}
	}
	must(t, cmd.Process.Signal(sig))
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	select {
	case err = <-waited:
	case <-time.After(10 * time.Second):
		cmd.Process.Kill()
		<-waited
		t.Fatalf("%s: the daemon did not stop", args)
	}
	code := 0
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		code = exit.ExitCode()
	}
	return stderr.String(), code
}

// The real main: SIGXCPU stops the daemon with exit status 1, its log line
// and the goroutine dump, which comes once run has returned (here the
// alarm's grace for a slow stop is 5 s, past main's wait of a second);
// SIGTERM stops it with status 0.
func TestMainSignals(t *testing.T) {
	for _, tc := range []struct {
		sig  syscall.Signal
		code int
		line string
	}{
		{syscall.SIGXCPU, 1, "a real-time thread ran for 500ms without pausing; stopping"},
		{syscall.SIGTERM, 0, "stopping"},
	} {
		l, err := listen("127.0.0.1:0")
		must(t, err)
		addr := l.Addr().String()
		l.Close()
		cmd := exec.Command(os.Args[0], "-test.run=^TestMainHelper$")
		cmd.Env = append(os.Environ(), "PCM_BRIDGE_MAIN=-source tone -listen "+addr+" -rt-limit 500ms", "PCM_BRIDGE_DUMP_GRACE=5s")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		must(t, cmd.Start())
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if res, err := http.Head("http://" + addr + "/v1/pcm"); err == nil {
				res.Body.Close()
				break
			}
			if time.Now().After(deadline) {
				cmd.Process.Kill()
				t.Fatalf("%v: the daemon did not start: %s", tc.sig, stderr.String())
			}
		}
		must(t, cmd.Process.Signal(tc.sig))
		waited := make(chan error, 1)
		go func() { waited <- cmd.Wait() }()
		select {
		case err = <-waited:
		case <-time.After(10 * time.Second):
			cmd.Process.Kill()
			<-waited
			t.Fatalf("%v: the daemon did not stop", tc.sig)
		}
		code := 0
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		}
		dumped := strings.Contains(stderr.String(), "goroutines when the real-time limit fired:")
		if code != tc.code || !strings.Contains(stderr.String(), tc.line) || dumped != (tc.sig == syscall.SIGXCPU) {
			t.Errorf("%v: exit status %d, want %d, dump %t; log:\n%.2000s", tc.sig, code, tc.code, dumped, stderr.String())
		}
	}
}

// The real main at the on-phone test's limit of 100 ms (the kernel kills at
// 200 ms), with a fake /proc/self: on SIGXCPU the line reaches stderr and the
// log file, the look at the threads (its window a fifth of the limit, 20 ms;
// user and system time, wchan) follows, and the goroutine dump comes within
// the 100 ms before the kill would come, the stop being quick here. The
// kill itself does not exist on the Mac: TestRealtimeLimitLineReachesStderr
// has it on the phone.
func TestMainAlarmFitsTheLimit(t *testing.T) {
	fake := t.TempDir()
	for tid, line := range map[string]string{"1": "50 3 (pcm-bridge) R", "2": "1 (pcm-bridge) S"} {
		writeFakeTask(t, filepath.Join(fake, "task", tid), tid, line)
		must(t, os.WriteFile(filepath.Join(fake, "task", tid, "wchan"), []byte("do_epoll_wait"), 0o600))
	}
	l, err := listen("127.0.0.1:0")
	must(t, err)
	addr := l.Addr().String()
	l.Close()
	logPath := filepath.Join(t.TempDir(), "pcm-bridge.log")
	cmd := exec.Command(os.Args[0], "-test.run=^TestMainHelper$")
	cmd.Env = append(os.Environ(), "PCM_BRIDGE_MAIN=-source tone -rt-limit 100ms -log-file "+logPath+" -listen "+addr, "PCM_BRIDGE_FAKE_PROC="+fake)
	stderr, err := cmd.StderrPipe()
	must(t, err)
	must(t, cmd.Start())
	defer cmd.Process.Kill()
	type line struct {
		text string
		at   time.Time
	}
	lines := make(chan line, 1000)
	go func() {
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			lines <- line{sc.Text(), time.Now()}
		}
		close(lines)
	}()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if res, err := http.Head("http://" + addr + "/v1/pcm"); err == nil {
			res.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the daemon did not start")
		}
	}
	must(t, cmd.Process.Signal(syscall.SIGXCPU))
	var alarmAt, lookAt, dumpAt time.Time
	var all []string
	for l := range lines {
		all = append(all, l.text)
		switch {
		case strings.Contains(l.text, "a real-time thread ran for 100ms without pausing") && alarmAt.IsZero():
			alarmAt = l.at
		case strings.HasPrefix(l.text, "threads by processor time in 20ms:"):
			lookAt = l.at
		case strings.HasPrefix(l.text, "goroutines when the real-time limit fired:"):
			dumpAt = l.at
		}
	}
	err = cmd.Wait()
	var exit *exec.ExitError
	logged, _ := os.ReadFile(logPath)
	text := strings.Join(all, "\n")
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || alarmAt.IsZero() || lookAt.Before(alarmAt) || dumpAt.Before(lookAt) ||
		!strings.Contains(text, "thread 1 (pcm-bridge) R, FIFO 10: ") || !strings.Contains(text, "(user ") || !strings.Contains(text, ", wchan do_epoll_wait") ||
		!strings.Contains(string(logged), "a real-time thread ran for 100ms without pausing") {
		t.Fatalf("ended with %v; stderr:\n%.3000s\nlog:\n%s", err, text, logged)
	}
	if took := dumpAt.Sub(alarmAt); took > 100*time.Millisecond {
		t.Errorf("the dump came %v after the line: past the 100 ms before the kill", took)
	}
	t.Logf("the look %v and the dump %v after the line", lookAt.Sub(alarmAt), dumpAt.Sub(alarmAt))
}

// The watcher's own safety net: a watcher that spins once it is set up ends
// on SIGXCPU with status 3 at once. On the phone the kernel sends that signal
// at its limit of 200 ms (TestWatcherStopsAtItsLimit, which also checks the
// limit and the priority); here, where there is no such limit, the test
// sends it.
func TestWatcherEndsOnSIGXCPU(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestMainHelper$")
	cmd.Env = append(os.Environ(), fmt.Sprintf("PCM_BRIDGE_MAIN=-watch -watch-pid %d -watch-dir %s", os.Getpid(), t.TempDir()), "PCM_BRIDGE_WATCH_SPIN=1")
	stderr, err := cmd.StderrPipe()
	must(t, err)
	must(t, cmd.Start())
	defer cmd.Process.Kill()
	sc := bufio.NewScanner(stderr)
	for sc.Scan() {
		if strings.Contains(sc.Text(), "watcher: scheduling ") {
			break
		}
	}
	time.Sleep(50 * time.Millisecond) // spinning now
	start := time.Now()
	must(t, cmd.Process.Signal(syscall.SIGXCPU))
	go io.Copy(io.Discard, stderr)
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	select {
	case err = <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("the spinning watcher did not end within 2 s of SIGXCPU") // the deferred Kill ends it
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 3 || time.Since(start) > 400*time.Millisecond {
		t.Fatalf("the spinning watcher ended with %v after %v", err, time.Since(start))
	}
}
