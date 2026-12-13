//go:build linux && (arm64 || amd64)

package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

func policy(tid int) int {
	p, _, errno := syscall.RawSyscall(syscall.SYS_SCHED_GETSCHEDULER, uintptr(tid), 0, 0)
	if errno != 0 {
		return -1
	}
	return int(p) &^ schedResetOnFork
}

// childPolicy starts cat reading its own /proc/self/stat and returns field
// 41, the scheduling policy, as the kernel gave it to the child.
func childPolicy(t *testing.T, start func(*exec.Cmd) error) string {
	t.Helper()
	var out bytes.Buffer
	cmd := exec.Command("cat", "/proc/self/stat")
	cmd.Stdout = &out
	if err := start(cmd); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	stat := out.String()
	if fields := strings.Fields(stat[strings.LastIndexByte(stat, ')')+1:]); len(fields) > 38 {
		return fields[38]
	}
	t.Fatalf("unexpected stat %q", stat)
	return ""
}

// lowerAll puts every thread back to normal scheduling.
func lowerAll() {
	param := struct{ priority int32 }{0}
	tasks, _ := os.ReadDir("/proc/self/task")
	for _, task := range tasks {
		tid, _ := strconv.Atoi(task.Name())
		syscall.Syscall(syscall.SYS_SCHED_SETSCHEDULER, uintptr(tid), schedOther, uintptr(unsafe.Pointer(&param)))
	}
}

// Runs on the phone as root: build with
// GOOS=linux GOARCH=arm64 go test -c -o out/pcm-bridge-test-arm64 .
// and run ./pcm-bridge-test-arm64 -test.run 'Realtime|CaptureCard' -test.v
func TestRealtimeAllThreads(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("raising the priority needs root")
	}
	// The limit first, as the daemon does; no thread here spins.
	if err := limitRealtime(time.Second); err != nil {
		t.Fatal(err)
	}
	if err := realtime(10); err != nil {
		t.Fatal(err)
	}
	defer lowerAll()

	// Threads the runtime starts afterwards inherit the priority: eight
	// goroutines hold their threads, so the runtime has to start more.
	done, hold := make(chan struct{}), make(chan struct{})
	defer close(hold)
	for range 8 {
		go func() {
			runtime.LockOSThread()
			syscall.Getpid()
			done <- struct{}{}
			<-hold
		}()
	}
	for range 8 {
		<-done
	}
	// Children: through startChild at normal priority; a child started from
	// any other thread inherits real-time priority, which is why the daemon
	// starts children only through startChild.
	if p := childPolicy(t, startChild); p != "0" {
		t.Errorf("a child started through startChild has policy %s, want 0", p)
	}
	if p := childPolicy(t, (*exec.Cmd).Start); p != "1" && p != "2" {
		t.Errorf("control: a child started from a real-time thread has policy %s, want 1 or 2", p)
	}
	tasks, err := os.ReadDir("/proc/self/task")
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) < 10 {
		t.Fatalf("only %d threads; the runtime started none for the held goroutines", len(tasks))
	}
	for _, task := range tasks {
		tid, _ := strconv.Atoi(task.Name())
		// -1: the thread ended between the listing and the question.
		if got := policy(tid); got != 1 && got != 2 && got != -1 {
			comm, _ := os.ReadFile(filepath.Join("/proc/self/task", task.Name(), "comm"))
			t.Errorf("thread %d (%s) has policy %d, want real-time", tid, strings.TrimSpace(string(comm)), got)
		}
	}
}

// Runs only as a child process of TestRealtimeLimitStopsSpinner. It sets the
// limit before it raises itself, and gives up after 5 s if the limit never
// fires. GOMAXPROCS 1 keeps Go from moving the spin to a fresh thread.
func TestRealtimeLimitHelper(t *testing.T) {
	mode := os.Getenv("PCM_BRIDGE_SPIN")
	if mode == "" {
		t.Skip("runs only as a child of TestRealtimeLimitStopsSpinner")
	}
	runtime.GOMAXPROCS(1)
	if err := limitRealtime(200 * time.Millisecond); err != nil {
		fmt.Println("limit:", err)
		os.Exit(5)
	}
	if mode == "notify" {
		xcpu := make(chan os.Signal, 1)
		signal.Notify(xcpu, syscall.SIGXCPU)
		go func() {
			<-xcpu
			fmt.Printf("xcpu %d\n", time.Now().UnixNano())
			os.Exit(3)
		}()
	}
	if err := realtime(10); err != nil {
		fmt.Println("realtime:", err)
		os.Exit(6)
	}
	fmt.Printf("spin %d\n", time.Now().UnixNano())
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); {
	}
	os.Exit(4)
}

// A process whose real-time thread spins is stopped by RLIMIT_RTTIME: with
// SIGXCPU at the soft limit when it listens for it (the daemon does), and
// killed at the hard limit when it does not. Soft 200 ms, hard 400 ms.
func TestRealtimeLimitStopsSpinner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("raising the priority needs root")
	}
	for _, mode := range []string{"notify", "kill"} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestRealtimeLimitHelper$")
		cmd.Env = append(os.Environ(), "PCM_BRIDGE_SPIN="+mode)
		out, err := cmd.CombinedOutput()
		ended := time.Now().UnixNano()
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatalf("%s: %v\n%s", mode, err, out)
		}
		// How long it spun: from the spin line to the SIGXCPU line, or to its end.
		var spin, xcpu int64
		for _, line := range strings.Split(string(out), "\n") {
			fmt.Sscanf(line, "spin %d", &spin)
			fmt.Sscanf(line, "xcpu %d", &xcpu)
		}
		if xcpu == 0 {
			xcpu = ended
		}
		spun := time.Duration(xcpu - spin)
		status := exit.Sys().(syscall.WaitStatus)
		low, high := 180*time.Millisecond, 1500*time.Millisecond // soft limit 200 ms
		if mode == "kill" {
			low, high = 360*time.Millisecond, 2000*time.Millisecond // hard limit 400 ms
		}
		switch {
		case spin == 0:
			t.Errorf("%s: never started spinning\n%s", mode, out)
		case status.Exited() && status.ExitStatus() == 4:
			t.Errorf("%s: the limit never fired in 5 s", mode)
		case mode == "notify" && !(status.Exited() && status.ExitStatus() == 3):
			t.Errorf("notify: %v, want exit status 3 from the SIGXCPU handler\n%s", status, out)
		case mode == "kill" && !(status.Signaled() && status.Signal() == syscall.SIGKILL):
			t.Errorf("kill: %v, want killed by SIGKILL\n%s", status, out)
		case spun < low || spun > high:
			t.Errorf("%s: stopped after spinning %v, want %v to %v", mode, spun, low, high)
		}
		t.Logf("%s: %v after spinning %v", mode, status, spun)
	}
}

// A raise that fails leaves every thread at normal priority, including
// threads that were real-time before: the threads are raised first, then a
// raise to priority 100, which the kernel refuses, must lower them all.
func TestRealtimeAllOrNothing(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	if err := limitRealtime(time.Second); err != nil {
		t.Fatal(err)
	}
	defer lowerAll()
	if err := realtime(10); err != nil {
		t.Fatal(err)
	}
	if policy(syscall.Gettid()) == 0 {
		t.Fatal("not raised to begin with")
	}
	if err := realtime(100); err == nil {
		t.Fatal("priority 100 accepted")
	}
	tasks, _ := os.ReadDir("/proc/self/task")
	for _, task := range tasks {
		tid, _ := strconv.Atoi(task.Name())
		if got := policy(tid); got != 0 && got != -1 {
			t.Errorf("thread %d left at policy %d after a failed raise", tid, got)
		}
	}
}

// getprop starts through the child thread.
func TestGetpropThroughChildThread(t *testing.T) {
	before := childrenStarted.Load()
	if androidProps() == nil {
		t.Skip("no getprop: not Android")
	}
	if n := childrenStarted.Load() - before; n != 1 {
		t.Fatalf("%d processes started through startChild for one getprop", n)
	}
}

// Runs on the phone as root with the bridge stopped: a capture card opened
// the way the daemon opens it reads blocking. Skips when there is no card.
func TestCaptureCardReadsBlocking(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("opening a sound card needs root")
	}
	c := defaults()
	c.kind, c.pick = "alsa", newCardPicker()
	cards, err := c.pick.candidates(c.asound, c.cards, c.device)
	if err != nil {
		t.Skip("no capture card:", err)
	}
	s, err := openCard(c, cards[0])
	if errors.Is(err, syscall.EBUSY) {
		t.Skip("the card is busy; stop the bridge first")
	}
	if err != nil {
		t.Skip("card did not open in the daemon's format:", err)
	}
	src := s.(*alsaSource)
	defer src.Close()
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(src.fd), syscall.F_GETFL, 0)
	if errno != 0 || flags&syscall.O_NONBLOCK != 0 {
		t.Fatalf("opened card flags %#x (%v): still non-blocking", flags, errno)
	}
	result := make(chan error, 1)
	go func() {
		_, err := src.ReadFrames(make([]frame, src.period))
		result <- err
	}()
	select {
	case err := <-result:
		// A host is sending: frames, or an overrun at the start.
		if errors.Is(err, syscall.EAGAIN) {
			t.Fatal("read returned EAGAIN")
		}
	case <-time.After(time.Second):
		// No host sending: the read waits, as it should.
	}
}

// The daemon under the real-time limit: a goroutine spins at real-time
// priority, SIGXCPU comes at 100 ms and the kernel's kill at 200 ms. The
// limit's line is on stderr (the boot service keeps that file) and in the
// log file before the process ends, whether the stop finishes first (status
// 1) or the kill (SIGKILL), with the look at the threads (its window a fifth
// of the limit, 20 ms here; user and system time, wchan) and the goroutine
// dump after it. 0.5.7 failed it on the phone: its look took 100 ms before
// the log line, and the kill came first.
func TestRealtimeLimitLineReachesStderr(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("raising the priority needs root")
	}
	l, err := listen("127.0.0.1:0")
	must(t, err)
	addr := l.Addr().String()
	l.Close()
	logPath := filepath.Join(t.TempDir(), "pcm-bridge.log")
	cmd := exec.Command(os.Args[0], "-test.run=^TestMainHelper$")
	cmd.Env = append(os.Environ(), "PCM_BRIDGE_MAIN=-source alsa -cards no-such-card -rt-limit 100ms -log-file "+logPath+" -listen "+addr,
		"PCM_BRIDGE_SPIN_AFTER=500ms")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	must(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err = <-done:
	case <-time.After(20 * time.Second):
		cmd.Process.Kill()
		<-done
		t.Fatal("the spinning daemon was not stopped within 20 s")
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("ended with %v\n%s", err, stderr.String())
	}
	status := exit.Sys().(syscall.WaitStatus)
	line := "a real-time thread ran for 100ms without pausing"
	logged, _ := os.ReadFile(logPath)
	if !(status.Signaled() && status.Signal() == syscall.SIGKILL) && !(status.Exited() && status.ExitStatus() == 1) {
		t.Errorf("ended with %v, want status 1 or SIGKILL", status)
	}
	look := strings.Index(stderr.String(), "threads by processor time in 20ms:\nthread ")
	if !strings.Contains(stderr.String(), line) || !strings.Contains(stderr.String(), "goroutines when the real-time limit fired:") ||
		strings.Index(stderr.String(), line) > strings.Index(stderr.String(), "goroutines when") ||
		look < strings.Index(stderr.String(), line) || look > strings.Index(stderr.String(), "goroutines when") ||
		!strings.Contains(stderr.String(), "(user ") || !strings.Contains(stderr.String(), ", wchan ") {
		t.Errorf("stderr lacks the line, the look at the threads or the dump after them:\n%.3000s", stderr.String())
	}
	if !strings.Contains(string(logged), line) {
		t.Errorf("the log file lacks the line:\n%s", logged)
	}
	t.Logf("ended with %v", status)
}
