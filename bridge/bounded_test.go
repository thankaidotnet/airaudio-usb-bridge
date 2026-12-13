package main

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// block sets a hold on every operation of the fake until the test ends.
func block(t *testing.T, f *fakeConfigFS) {
	release := make(chan struct{})
	f.hold.Store(&release)
	t.Cleanup(func() { close(release) })
}

func quietLog(t *testing.T) *bytes.Buffer {
	var out bytes.Buffer
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &out
}

func TestBoundedFS(t *testing.T) {
	out := quietLog(t)
	p := newFakePhone(t, "uac2")
	b := newBoundedFS(p.fs, 50*time.Millisecond)
	udc := filepath.Join(p.gadget, "UDC")
	if v, err := b.Read(udc); err != nil || v != "a600000.dwc3" || b.Stuck() != "" {
		t.Fatal(v, err)
	}
	block(t, p.fs)
	start := time.Now()
	if _, err := b.Read(udc); !errors.Is(err, errStuck) {
		t.Fatal(err)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("a blocked read held the caller for %v", took)
	}
	if !strings.HasSuffix(b.Stuck(), "UDC") {
		t.Fatal(b.Stuck())
	}
	// Every later call fails at once, without going near the kernel.
	start = time.Now()
	for range 100 {
		if err := b.Write(udc, "none"); !errors.Is(err, errStuck) {
			t.Fatal(err)
		}
		if b.Exists(udc) {
			t.Fatal("exists while stuck")
		}
	}
	if took := time.Since(start); took > 100*time.Millisecond {
		t.Fatalf("calls after the stall took %v", took)
	}
	if n := strings.Count(out.String(), "did not return"); n != 1 {
		t.Fatalf("logged %d times", n)
	}
}

func TestBoundedProps(t *testing.T) {
	quietLog(t)
	var calls atomic.Int32
	release := make(chan struct{})
	slow := atomic.Bool{}
	props := boundedProps(func() map[string]string {
		calls.Add(1)
		if slow.Load() {
			<-release
		}
		return map[string]string{"a": "b"}
	}, 50*time.Millisecond)
	if m := props(); m["a"] != "b" {
		t.Fatal(m)
	}
	slow.Store(true)
	start := time.Now()
	if m := props(); m != nil || time.Since(start) > time.Second {
		t.Fatal("a stuck getprop was waited for", m)
	}
	// While it is still out, no second one is started.
	if m := props(); m != nil || calls.Load() != 2 {
		t.Fatal("started another getprop while one was stuck", calls.Load())
	}
	slow.Store(false)
	close(release)
	for deadline := time.Now().Add(time.Second); props() == nil; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("getprop not used again after the stuck one returned")
		}
	}
}

// A kernel call that never returns: the manager stops touching USB, the
// status says so, and a stop does not wait for the kernel.
func TestGadgetStopsWhenUSBStuck(t *testing.T) {
	quietLog(t)
	p := newFakePhone(t, "uac2")
	p.env.fs = newBoundedFS(p.fs, 50*time.Millisecond)
	g := p.manager("uac2", "off")
	fast(g)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go g.run(ctx, done)
	for deadline := time.Now().Add(2 * time.Second); applied(g.state.Load()) != "uac2"; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("not set up")
		}
	}
	block(t, p.fs)
	for deadline := time.Now().Add(2 * time.Second); !errors.Is(g.state.Load().problem, errStuck); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("stall not noticed")
		}
	}
	p.fs.take()
	time.Sleep(100 * time.Millisecond)
	if ops := p.fs.take(); len(ops) != 0 {
		t.Fatalf("kept changing USB after the stall: %v", ops)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("stop waited for the stuck kernel call")
	}
	s := &statusSource{started: time.Now(), ring: newRing(1920), gadget: g, usb: &usbObserver{env: p.env}, rate: 48000}
	start := time.Now()
	r := s.report(time.Now())
	if time.Since(start) > time.Second || len(r.Messages) == 0 || r.Messages[0].Code != "usb_stuck" {
		t.Fatalf("status after the stall: %+v in %v", r.Messages, time.Since(start))
	}
}

// The first look after a quiet spell is current; within a second the same
// view is served without reading the port again.
func TestUSBObserverCachesForASecond(t *testing.T) {
	p := newFakePhone(t, "uac2")
	o := &usbObserver{env: p.env}
	now := time.Now()
	if v := o.look(now); !slices.Equal(v.functions, []string{"ffs.adb"}) || v.udc != "a600000.dwc3" || v.state != "configured" {
		t.Fatalf("first look: %+v", v)
	}
	p.android(t, "mtp")
	if v := o.look(now.Add(900 * time.Millisecond)); !slices.Equal(v.functions, []string{"ffs.adb"}) {
		t.Fatal("read again within the second", v)
	}
	// Minutes later (seen on the phone: a view from long before), the first
	// request gets the port as it is now.
	if v := o.look(now.Add(7 * time.Minute)); !slices.Equal(v.functions, []string{"ffs.adb", "mtp.gs0"}) {
		t.Fatal("stale view after a quiet spell", v)
	}
}

// A stuck read holds a request up for at most about 250 ms; then the last
// view is served.
func TestUSBObserverWaitsAtMost250ms(t *testing.T) {
	p := newFakePhone(t, "uac2")
	o := &usbObserver{env: p.env}
	now := time.Now()
	o.refresh(now)
	block(t, p.fs)
	for i := 1; i <= 3; i++ {
		start := time.Now()
		v := o.look(now.Add(time.Duration(i) * 2 * time.Second))
		took := time.Since(start)
		if !slices.Equal(v.functions, []string{"ffs.adb"}) || took < 200*time.Millisecond || took > 400*time.Millisecond {
			t.Fatalf("look %d with a stuck read: %v after %v", i, v, took)
		}
	}
}

// Every operation has the deadline.
func TestBoundedFSEveryOperation(t *testing.T) {
	quietLog(t)
	for name, op := range map[string]func(b *boundedFS, p *fakePhone) error{
		"mkdir": func(b *boundedFS, p *fakePhone) error { return b.Mkdir(p.function("uac2.pcm")) },
		"rmdir": func(b *boundedFS, p *fakePhone) error { return b.Rmdir(p.function("ffs.adb")) },
		"symlink": func(b *boundedFS, p *fakePhone) error {
			return b.Symlink(p.function("ffs.adb"), filepath.Join(p.config, "f9"))
		},
		"remove": func(b *boundedFS, p *fakePhone) error { return b.Remove(filepath.Join(p.config, "f1")) },
		"write":  func(b *boundedFS, p *fakePhone) error { return b.Write(filepath.Join(p.gadget, "idVendor"), "0x1d6b") },
		"readlink": func(b *boundedFS, p *fakePhone) error {
			_, err := b.Readlink(filepath.Join(p.config, "f1"))
			return err
		},
		"read": func(b *boundedFS, p *fakePhone) error {
			_, err := b.Read(filepath.Join(p.gadget, "UDC"))
			return err
		},
		"readdir": func(b *boundedFS, p *fakePhone) error {
			_, err := b.ReadDir(p.config)
			return err
		},
		"exists": func(b *boundedFS, p *fakePhone) error {
			if b.Exists(p.gadget) {
				return nil
			}
			return errStuck
		},
	} {
		p := newFakePhone(t, "uac2")
		b := newBoundedFS(p.fs, 30*time.Millisecond)
		block(t, p.fs)
		start := time.Now()
		if err := op(b, p); !errors.Is(err, errStuck) || time.Since(start) > time.Second || b.Stuck() == "" {
			t.Errorf("%s: %v after %v, stuck %q", name, err, time.Since(start), b.Stuck())
		}
	}
}

// A job handed to the worker while it was blocked runs after the stall
// was declared: it must not reach the kernel.
func TestBoundedFSQueuedJobAfterStall(t *testing.T) {
	quietLog(t)
	p := newFakePhone(t, "uac2")
	b := newBoundedFS(p.fs, 200*time.Millisecond)
	release := make(chan struct{})
	p.fs.hold.Store(&release)
	go b.Read(filepath.Join(p.gadget, "UDC")) // blocks the worker
	time.Sleep(100 * time.Millisecond)
	errc := make(chan error, 1)
	go func() { errc <- b.Write(filepath.Join(p.gadget, "UDC"), "none") }() // waits to be handed over
	time.Sleep(130 * time.Millisecond)                                      // the read is declared stuck at 200 ms
	if b.Stuck() == "" {
		t.Fatal("not stuck")
	}
	p.fs.hold.Store(nil)
	close(release) // the worker is free and takes the write before its caller gives up at 300 ms
	if err := <-errc; !errors.Is(err, errStuck) {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if ops := p.fs.take(); len(ops) != 0 {
		t.Fatalf("ran after the stall: %v", ops)
	}
	if v, _ := readAttr(filepath.Join(p.gadget, "UDC")); v != "a600000.dwc3" {
		t.Fatal("the controller was unbound after the stall")
	}
}

// After a stall nothing starts another worker or goroutine per call.
func TestBoundedFSNoSecondWorker(t *testing.T) {
	quietLog(t)
	p := newFakePhone(t, "uac2")
	b := newBoundedFS(p.fs, 30*time.Millisecond)
	block(t, p.fs)
	b.Read(filepath.Join(p.gadget, "UDC"))
	before := runtime.NumGoroutine()
	for range 200 {
		b.Write(filepath.Join(p.gadget, "UDC"), "none")
		b.Read(filepath.Join(p.gadget, "UDC"))
	}
	if after := runtime.NumGoroutine(); after > before+2 {
		t.Fatalf("goroutines %d -> %d after calls on a stalled interface", before, after)
	}
}

func TestCaptureBacksOffOnRepeatedOverruns(t *testing.T) {
	quietLog(t)
	r := newRing(1920)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	var reads atomic.Int64
	capture(ctx, r, func() (source, error) { return overrunSource{&reads}, nil }, false, 0)
	// One 5 ms period per read after the first four: about 40 in 200 ms.
	if n := reads.Load(); n > 100 || n < 10 || uint64(n) != r.snapshot().overruns {
		t.Fatalf("%d reads, %d overruns in 200 ms", n, r.snapshot().overruns)
	}
}

type overrunSource struct{ reads *atomic.Int64 }

func (overrunSource) Format() format { return format{rate: 48000, period: 240, periods: 4} }
func (overrunSource) Close() error   { return nil }
func (s overrunSource) ReadFrames([]frame) (int, error) {
	s.reads.Add(1)
	return 0, errOverrun
}
