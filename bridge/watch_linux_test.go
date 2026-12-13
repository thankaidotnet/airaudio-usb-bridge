//go:build linux

package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// A process that only spins, for TestWatcherCatchesSpinner.
func TestSpinnerHelper(t *testing.T) {
	if os.Getenv("PCM_BRIDGE_SPINNER") == "" {
		t.Skip("runs only as a child of TestWatcherCatchesSpinner")
	}
	runtime.LockOSThread()
	for {
	}
}

// On the phone, as root: the watcher, started as its own process with the
// pid of a process that spins, saves its file within a few seconds (the
// spinning thread in state R, every thread's files, the sysrq request, the
// kernel log) and sends that thread SIGQUIT: the process ends with Go's
// status 2, its stderr headed by the stack of the goroutine that spun (not
// "stack unavailable"); the watcher saves the end and stops.
func TestWatcherCatchesSpinner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("the watcher's real-time priority and the sysrq request need root")
	}
	dir := t.TempDir()
	spinner := exec.Command(os.Args[0], "-test.run=^TestSpinnerHelper$")
	spinner.Env = append(os.Environ(), "PCM_BRIDGE_SPINNER=1")
	var spun bytes.Buffer
	spinner.Stderr = &spun
	must(t, spinner.Start())
	spinnerEnded := make(chan error, 1)
	go func() { spinnerEnded <- spinner.Wait() }()
	defer spinner.Process.Kill()
	pid := spinner.Process.Pid
	watcher := exec.Command(os.Args[0], "-test.run=^TestMainHelper$")
	watcher.Env = append(os.Environ(), fmt.Sprintf("PCM_BRIDGE_MAIN=-watch -watch-pid %d -watch-dir %s", pid, dir))
	var stderr bytes.Buffer
	watcher.Stderr = &stderr
	must(t, watcher.Start())
	defer watcher.Process.Kill()
	ended := make(chan error, 1)
	go func() { ended <- watcher.Wait() }()

	find := func(exit bool) string {
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			names, _ := filepath.Glob(filepath.Join(dir, "watch-*.log"))
			for _, n := range names {
				if strings.HasSuffix(n, "-exit.log") == exit {
					b, _ := os.ReadFile(n)
					if strings.Contains(string(b), "== the end of the kernel log") {
						return string(b)
					}
				}
			}
		}
		t.Fatalf("no file after 10 s; the watcher said:\n%s", stderr.String())
		return ""
	}
	text := find(false)
	for _, want := range []string{fmt.Sprintf("of pid %d ran ", pid), "ms of the last ", "state R\n", "== every thread of pid ", "stack:",
		fmt.Sprintf("== SIGQUIT to thread %d of pid %d: sent", pid, pid), "== /proc/vmstat changes", "== /proc/interrupts changes", "== echo l > /proc/sysrq-trigger"} {
		if !strings.Contains(text, want) {
			t.Errorf("the file lacks %q:\n%.4000s", want, text)
		}
	}
	select {
	case err := <-spinnerEnded:
		var exit *exec.ExitError
		// The first goroutine block (after "SIGQUIT: quit" and the PC line):
		// the one on the thread the signal went to.
		first := spun.String()
		if i := strings.Index(first, "goroutine "); i >= 0 {
			first = first[i:]
			if j := strings.Index(first, "\n\ngoroutine "); j > 0 {
				first = first[:j]
			}
		}
		if !errors.As(err, &exit) || exit.ExitCode() != 2 || !strings.Contains(spun.String(), "SIGQUIT: quit") ||
			!strings.Contains(first, "TestSpinnerHelper") || strings.Contains(first, "stack unavailable") {
			t.Errorf("the spinner ended with %v; its stderr:\n%.3000s", err, spun.String())
		}
	case <-time.After(10 * time.Second):
		spinner.Process.Kill()
		<-spinnerEnded
		t.Errorf("the spinner did not end on the watcher's SIGQUIT")
	}
	exit := find(true)
	if !strings.Contains(exit, fmt.Sprintf("pid %d ended; the boot service saw exit code not known", pid)) {
		t.Errorf("the exit file:\n%.2000s", exit)
	}
	select {
	case err := <-ended:
		if err != nil {
			t.Errorf("the watcher ended with %v:\n%s", err, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Errorf("the watcher did not stop after its pid ended:\n%s", stderr.String())
	}
	t.Logf("the watcher said:\n%s", stderr.String())
}

// On the phone, as root: the watcher's own safety net. It runs at real-time
// priority 20 (the kernel may turn FIFO into RR) with a limit on real-time
// running of 200 ms (hard 400 ms), as /proc/self says; a watcher that spins
// once it is set up gets SIGXCPU at 200 ms and ends with status 3 before the
// kernel's kill at 400 ms.
func TestWatcherStopsAtItsLimit(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("real-time priority needs root")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestMainHelper$")
	cmd.Env = append(os.Environ(), fmt.Sprintf("PCM_BRIDGE_MAIN=-watch -watch-pid %d -watch-dir %s", os.Getpid(), t.TempDir()), "PCM_BRIDGE_WATCH_SPIN=1")
	pipe, err := cmd.StderrPipe()
	must(t, err)
	must(t, cmd.Start())
	var text strings.Builder
	var spinning time.Time // when it said how it runs: it spins from then on
	read := make(chan struct{})
	go func() {
		defer close(read)
		sc := bufio.NewScanner(pipe)
		for sc.Scan() {
			if strings.Contains(sc.Text(), "watcher: scheduling ") {
				spinning = time.Now()
			}
			text.WriteString(sc.Text() + "\n")
		}
	}()
	ended := make(chan error, 1)
	go func() { <-read; ended <- cmd.Wait() }()
	select {
	case err = <-ended:
	case <-time.After(5 * time.Second):
		cmd.Process.Kill()
		<-ended
		t.Fatalf("the spinning watcher did not end within 5 s:\n%s", text.String())
	}
	took := time.Since(spinning)
	var exit *exec.ExitError
	out := text.String()
	if !errors.As(err, &exit) || exit.ExitCode() != 3 || spinning.IsZero() || took > 500*time.Millisecond {
		t.Errorf("the spinning watcher ended with %v, %v after it began to spin (want status 3 within about 400 ms, not the kernel's kill):\n%s", err, took, out)
	}
	if !strings.Contains(out, "watcher: scheduling FIFO 20; real-time timeout 200000 400000 us") &&
		!strings.Contains(out, "watcher: scheduling RR 20; real-time timeout 200000 400000 us") {
		t.Errorf("its priority or limit:\n%s", out)
	}
	if !strings.Contains(out, "ran 200ms without pausing itself; it stops") {
		t.Errorf("no line from its SIGXCPU handler:\n%s", out)
	}
	t.Logf("ended with %v, %v after it began to spin", err, took)
}

// The watcher's children (the kernel log, the sysrq request) start through
// startChild, so at normal priority, never from its real-time threads
// (TestRealtimeAllThreads checks startChild's priority itself).
func TestWatcherChildrenAtNormalPriority(t *testing.T) {
	saved := dmesgCommand
	defer func() { dmesgCommand = saved }()
	dmesgCommand = []string{"echo", "the kernel log"}
	before := childrenStarted.Load()
	if out := dmesgTail(); out != "the kernel log\n" {
		t.Fatalf("dmesg: %q", out)
	}
	trigger := filepath.Join(t.TempDir(), "sysrq-trigger")
	if err := sysrqWrite(trigger); err != nil {
		t.Fatal(err)
	}
	if n := childrenStarted.Load() - before; n != 2 {
		t.Fatalf("%d of the watcher's 2 children started through startChild", n)
	}
}
