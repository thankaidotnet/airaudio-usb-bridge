package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// pipeSource reads 5 ms periods from a pipe that another process fills in
// real time. Each read blocks in the kernel until the period is there, as an
// ALSA read does, so the daemon's side costs what it costs on the phone:
// one blocking system call per period and a wake-up when it returns.
type pipeSource struct {
	fd  int
	raw []byte
}

func (s *pipeSource) Format() format {
	return format{rate: 48000, period: 240, periods: 16, buffer: 3840}
}

func (s *pipeSource) ReadFrames(dst []frame) (int, error) {
	b := s.raw[:len(dst)*frameBytes]
	for got := 0; got < len(b); {
		n, err := syscall.Read(s.fd, b[got:])
		switch {
		case err == syscall.EINTR:
			continue
		case err != nil:
			return 0, err
		case n == 0:
			return 0, io.EOF
		}
		got += n
	}
	for i := range dst {
		dst[i] = frame{int16(binary.LittleEndian.Uint16(b[4*i:])), int16(binary.LittleEndian.Uint16(b[4*i+2:]))}
	}
	return len(dst), nil
}

func (s *pipeSource) Close() error { return syscall.Close(s.fd) }

type pipelineCost struct {
	cpu, user, sys                 time.Duration // per second of audio
	voluntary, involuntary, allocs float64       // per 5 ms period
	threads                        int
	client                         string
}

// measurePipeline runs the real pipeline: a source paced by a child process
// (the clock), capture, the ring, the /v1/pcm writer, and a client in the
// same child reading ?rate=44100. It returns this process's processor time
// per second of audio over length, after half a second to settle. The child's
// own time is not counted.
func measurePipeline(t *testing.T, length time.Duration) pipelineCost {
	t.Helper()
	var p [2]int
	if err := syscall.Pipe(p[:]); err != nil {
		t.Fatal(err)
	}
	syscall.CloseOnExec(p[0])
	clock := os.NewFile(uintptr(p[1]), "clock")
	opened := false
	open := func() (source, error) {
		if opened {
			return nil, io.EOF
		}
		opened = true
		return &pipeSource{fd: p[0], raw: make([]byte, 240*frameBytes)}, nil
	}
	r := newRing(48000 * 100 / 1000) // the derived ring for 64 requests
	l, err := listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: &endpoint{r, 48000, newFilter(48000, 44100)}}
	go server.Serve(l)
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	captured := make(chan struct{})
	go func() {
		defer close(captured)
		_ = capture(ctx, r, open, false, 0)
	}()
	defer func() { cancel(); <-captured }()

	settle := 500 * time.Millisecond
	cmd := exec.Command(os.Args[0], "-test.run=^TestPipelineHelper$")
	cmd.Env = append(os.Environ(), "PCM_BRIDGE_PIPELINE="+l.Addr().String(),
		"PCM_BRIDGE_PIPELINE_LENGTH="+(settle+length+time.Second).String())
	cmd.ExtraFiles = []*os.File{clock}
	out, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	clock.Close() // the child's copy alone keeps the pipe open, and capture reading
	if err != nil {
		t.Fatal(err)
	}
	kill := time.AfterFunc(length+30*time.Second, func() { _ = cmd.Process.Kill() })
	defer kill.Stop()

	for deadline := time.Now().Add(10 * time.Second); r.snapshot().client != attached; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			t.Fatal("the client did not attach")
		}
	}
	time.Sleep(settle)
	var before, after syscall.Rusage
	var mBefore, mAfter runtime.MemStats
	runtime.ReadMemStats(&mBefore)
	start := time.Now()
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &before); err != nil {
		t.Fatal(err)
	}
	time.Sleep(length)
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &after); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	runtime.ReadMemStats(&mAfter)
	threads, _ := runtime.ThreadCreateProfile(nil)

	var report strings.Builder
	scan := bufio.NewScanner(out)
	for scan.Scan() {
		if line, ok := strings.CutPrefix(scan.Text(), "pipeline: "); ok {
			report.WriteString(line)
		}
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("client: %v", err)
	}
	periods := elapsed.Seconds() * 200
	perSecond := func(d time.Duration) time.Duration { return time.Duration(float64(d) / elapsed.Seconds()) }
	user := time.Duration(after.Utime.Nano() - before.Utime.Nano())
	sys := time.Duration(after.Stime.Nano() - before.Stime.Nano())
	return pipelineCost{
		cpu: perSecond(user + sys), user: perSecond(user), sys: perSecond(sys),
		voluntary:   float64(after.Nvcsw-before.Nvcsw) / periods,
		involuntary: float64(after.Nivcsw-before.Nivcsw) / periods,
		allocs:      float64(mAfter.Mallocs-mBefore.Mallocs) / periods,
		threads:     threads,
		client:      report.String(),
	}
}

func (c pipelineCost) String() string {
	return fmt.Sprintf("%.1f ms of processor per second of audio (user %.1f, system %.1f); per 5 ms period: %.2f voluntary and %.2f involuntary context switches, %.2f allocations; %d threads; client: %s",
		float64(c.cpu)/1e6, float64(c.user)/1e6, float64(c.sys)/1e6, c.voluntary, c.involuntary, c.allocs, c.threads, c.client)
}

// The whole pipeline at 48 kHz in and ?rate=44100 out costs this process
// little processor time. The bound is generous on purpose (a phone's small
// core, a busy machine); the figures themselves are the point, in the log,
// with and without capture's yield to the writer.
func TestPipelineCPU(t *testing.T) {
	if testing.Short() {
		t.Skip("takes eight seconds")
	}
	cost := measurePipeline(t, 3*time.Second)
	t.Logf("as built: %v", cost)
	skipYield.Store(true)
	defer skipYield.Store(false)
	without := measurePipeline(t, 2*time.Second)
	t.Logf("without the yield: %v", without)
	if cost.cpu > 300*time.Millisecond {
		t.Fatalf("%v of processor per second of audio", cost.cpu)
	}
	// Nothing in the stream loop allocates; a few allocations elsewhere in
	// the process (the test, the runtime) stay far below one a period.
	if cost.allocs > 0.1 {
		t.Fatalf("%.2f allocations per period", cost.allocs)
	}
}

// orderSource delivers periods at once and notes, at each read, whether the
// goroutine waiting on the ring has run since the read before.
type orderSource struct {
	woken       *atomic.Int64
	reads, seen int
	last        int64
}

func (s *orderSource) Format() format {
	return format{rate: 48000, period: 240, periods: 4, buffer: 960}
}
func (s *orderSource) Close() error { return nil }
func (s *orderSource) ReadFrames(dst []frame) (int, error) {
	if s.reads++; s.reads > 200 {
		return 0, io.EOF
	}
	if w := s.woken.Load(); s.reads > 1 && w > s.last {
		s.seen++
	}
	s.last = s.woken.Load()
	return len(dst), nil
}

// After each period, capture lets the writer it has just woken run before it
// reads again. With a single processor the order shows: a goroutine waiting
// on the ring's ready channel counts its wake-ups, and the source looks at
// the count at each read. (The race detector shuffles run queues now and
// then, hence 90% rather than all.)
func TestCaptureYieldsToWriter(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	r := newRing(4800)
	var woken atomic.Int64
	stop := make(chan struct{})
	waiting := make(chan struct{})
	go func() {
		defer close(waiting)
		buf := make([]frame, 480)
		for {
			select {
			case <-r.ready:
				r.take(buf)
				woken.Add(1)
			case <-stop:
				return
			}
		}
	}()
	src := &orderSource{woken: &woken}
	if err := capture(context.Background(), r, func() (source, error) { return src, nil }, false, 0); err != nil {
		t.Fatal(err)
	}
	close(stop)
	<-waiting
	if src.seen < 180 {
		t.Fatalf("the writer ran before %d of 199 reads", src.seen)
	}
}

// The clock and the client for measurePipeline, in a child process: it
// writes a 997 Hz tone into fd 3 one 5 ms period at a time, reads
// /v1/pcm?rate=44100 and reports what arrived and how evenly.
func TestPipelineHelper(t *testing.T) {
	addr := os.Getenv("PCM_BRIDGE_PIPELINE")
	if addr == "" {
		t.Skip("runs only as a child of TestPipelineCPU")
	}
	length, err := time.ParseDuration(os.Getenv("PCM_BRIDGE_PIPELINE_LENGTH"))
	if err != nil {
		t.Fatal(err)
	}
	clock := os.NewFile(3, "clock")
	conn, err := net.Dial("tcp4", addr)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(conn, "GET /v1/pcm?rate=44100 HTTP/1.1\r\nHost: %s\r\n\r\n", addr)
	end := time.Now().Add(length)
	done := make(chan string)
	go func() {
		_ = conn.SetReadDeadline(end)
		buf := make([]byte, 1<<16)
		var total, reads int
		var first, last time.Time
		var worst time.Duration
		for {
			n, err := conn.Read(buf)
			now := time.Now()
			if n > 0 {
				if first.IsZero() {
					first = now
				} else if now.Sub(first) > time.Second {
					worst = max(worst, now.Sub(last))
					total += n
					reads++
				}
				last = now
			}
			if err != nil {
				break
			}
		}
		span := last.Sub(first) - time.Second
		done <- fmt.Sprintf("%.0f bytes/s (44.1 kHz stereo and its chunk framing: 178300), %.2f reads per 5 ms, longest gap %v",
			float64(total)/span.Seconds(), float64(reads)/span.Seconds()/200, worst.Round(100*time.Microsecond))
	}()
	period := make([]byte, 240*frameBytes)
	due := time.Now()
	for index := 0; time.Now().Before(end); index += 240 {
		for i := range 240 {
			v := uint16(int16(12000 * math.Sin(2*math.Pi*997*float64((index+i)%48000)/48000)))
			binary.LittleEndian.PutUint16(period[4*i:], v)
			binary.LittleEndian.PutUint16(period[4*i+2:], v)
		}
		if _, err := clock.Write(period); err != nil {
			t.Fatal(err)
		}
		due = due.Add(5 * time.Millisecond)
		time.Sleep(time.Until(due))
	}
	fmt.Println("pipeline: " + <-done)
	conn.Close()
	os.Exit(0)
}
