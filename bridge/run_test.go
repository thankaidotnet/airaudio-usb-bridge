package main

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// fastGadgets shortens the waits of every gadget manager run starts.
func fastGadgets(t *testing.T) {
	saved := gadgetTimes
	gadgetTimes = gadgetTiming{interval: 20 * time.Millisecond, quiet: 60 * time.Millisecond, staleAfter: time.Second,
		minGap: 100 * time.Millisecond, waitHost: time.Second}
	t.Cleanup(func() { gadgetTimes = saved })
}

func TestFlagDefaults(t *testing.T) {
	c := defaults()
	if c.gadget != "off" || c.gadgetADB != "auto" || c.cards != "auto" || c.wakeLock || c.logFile != "" || c.check || c.showVersion ||
		c.asound != "/proc/asound" || c.sysPower != "/sys/power" || c.rtPriority != 10 || c.rtLimit != 500*time.Millisecond || c.requests != 64 {
		t.Fatalf("%+v", c)
	}
	if err := c.validate(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		requests int
		limit    time.Duration
		ok       bool
	}{
		{1, 0, true}, {64, 100 * time.Millisecond, true}, {64, 2 * time.Second, true},
		{0, 500 * time.Millisecond, false}, {65, 500 * time.Millisecond, false}, {256, 500 * time.Millisecond, false}, {-1, 500 * time.Millisecond, false},
		{16, -time.Millisecond, false}, {16, 50 * time.Millisecond, false},
	} {
		c := defaults()
		c.requests, c.rtLimit = tc.requests, tc.limit
		if err := c.validate(); (err == nil) != tc.ok {
			t.Errorf("requests %d, rt-limit %v: %v", tc.requests, tc.limit, err)
		}
	}
}

// The buffer follows the queue when -periods and -ring-ms are not given.
func TestDerivedBuffers(t *testing.T) {
	for requests, want := range map[int][2]int{1: {4, 40}, 16: {4, 40}, 17: {5, 45}, 32: {8, 60}, 64: {16, 100}} {
		c := defaults()
		c.requests = requests
		c.deriveBuffers()
		if c.periods != want[0] || c.ringMS != want[1] {
			t.Errorf("%d requests: %d periods, %d ms ring, want %v", requests, c.periods, c.ringMS, want)
		}
		if err := c.validate(); err != nil {
			t.Errorf("%d requests: %v", requests, err)
		}
	}
	c := defaults()
	c.periods, c.ringMS, c.periodsSet, c.ringSet = 6, 50, true, true
	c.deriveBuffers()
	if c.periods != 6 || c.ringMS != 50 {
		t.Fatal("given values were replaced")
	}
	c = defaults()
	c.periods, c.periodsSet = 8, true
	c.deriveBuffers()
	if c.periods != 8 || c.ringMS != 60 {
		t.Fatalf("ring not derived from given periods: %d", c.ringMS)
	}
	c = defaults()
	c.kind = "tone"
	c.deriveBuffers()
	if c.periods != 4 || c.ringMS != 40 {
		t.Fatal("derived for a test source")
	}
}

// The queue is limited by the gadget's driver: up to the limit, the derived
// buffer fits its 16 periods and the idle time covers the buffer; one more
// breaks one of the two. At the default 5 ms periods the limit is 64.
func TestMaxRequests(t *testing.T) {
	if n := maxRequests(240, 48000); n != 64 || maxGadgetRequests != 64 {
		t.Fatalf("limit %d at 5 ms periods, %d in validation; want 64", n, maxGadgetRequests)
	}
	// At other periods the derived buffer never exceeds what the driver takes.
	c := defaults()
	c.period = 48
	c.deriveBuffers()
	if c.periods != gadgetMaxPeriods {
		t.Fatalf("%d periods of 1 ms for 64 requests, want the driver's %d", c.periods, gadgetMaxPeriods)
	}
	for _, pr := range [][2]int{{48, 48000}, {96, 48000}, {240, 48000}, {480, 48000}, {960, 48000}, {240, 44100}} {
		p := duration(pr[0], pr[1])
		most := maxRequests(pr[0], pr[1])
		works := func(q int) bool {
			n := derivedPeriods(q, p)
			fits := n <= gadgetMaxPeriods
			covered := n == 4 || max(minIdle, p+15*time.Millisecond+time.Duration(q)*time.Millisecond) >= time.Duration(n)*p
			return fits && covered
		}
		for q := 1; q <= most; q++ {
			if !works(q) {
				t.Fatalf("period %v: %d requests under the limit %d do not work", p, q, most)
			}
		}
		if most < 1 || works(most+1) {
			t.Errorf("period %v: limit %d, but %d works too", p, most, most+1)
		}
	}
}

// startRun runs the daemon with the tone source until the returned stop is
// called, which waits for run to return.
func startRun(t *testing.T, c config, env gadgetEnv) (string, func()) {
	t.Helper()
	l, err := listen("127.0.0.1:0")
	must(t, err)
	c.addr, c.kind = l.Addr().String(), "tone"
	l.Close()
	ctx, cancel := context.WithCancel(t.Context())
	errc := make(chan error, 1)
	go func() { errc <- run(ctx, c, env) }()
	base := "http://" + c.addr
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if res, err := http.Get(base + "/v1/status"); err == nil {
			res.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("daemon did not answer")
		}
	}
	return base, func() {
		t.Helper()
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

// getStatus reads /v1/status, waiting out the daemon's 20 requests a second.
func getStatus(t *testing.T, base string) statusReport {
	t.Helper()
	for {
		res, err := http.Get(base + "/v1/status")
		must(t, err)
		if res.StatusCode == http.StatusTooManyRequests {
			res.Body.Close()
			time.Sleep(100 * time.Millisecond)
			continue
		}
		defer res.Body.Close()
		var s statusReport
		must(t, json.NewDecoder(res.Body).Decode(&s))
		// Read to the end, so that the connection is used again: polling
		// with a new connection each time ran the Mac out of local ports
		// (each closed one waits 30 s) in a run of the suite with -race.
		io.Copy(io.Discard, res.Body)
		return s
	}
}

// run starts the gap logger and the status request limit.
func TestRunStartsLoggerAndLimit(t *testing.T) {
	quietLog(t)
	var r *ring
	onRing = func(got *ring) { r = got }
	t.Cleanup(func() { onRing = nil })
	base, stop := startRun(t, defaults(), newFakePhone(t).env)
	defer stop()
	r.gaps.found(time.Now(), 5*time.Millisecond)
	for deadline := time.Now().Add(2 * time.Second); len(r.gaps.notify) != 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("nobody logs the gaps")
		}
	}
	limited := 0
	for range 40 {
		res, err := http.Get(base + "/v1/status")
		must(t, err)
		res.Body.Close()
		if res.StatusCode == http.StatusTooManyRequests {
			limited++
		}
	}
	if limited == 0 {
		t.Fatal("40 status requests at once, none refused")
	}
}

func TestRunGadgetOffTouchesNothing(t *testing.T) {
	p := newFakePhone(t, "uac1spk", "uac2")
	before := p.state(t)
	p.env.props = func() map[string]string {
		t.Error("read system properties with -gadget off")
		return nil
	}
	c := defaults()
	base, stop := startRun(t, c, p.env)
	// The status still describes the port as it is: Android's adb.
	s := waitStatus(t, base, "the port", func(s statusReport) bool { return slices.Equal(s.Gadget.Functions, []string{"ffs.adb"}) })
	if s.Gadget.Requested != "off" || s.Gadget.Applied != "none" || s.Gadget.Active != "none" || !s.Gadget.ADB || s.Capabilities.UAC2 != nil {
		t.Fatalf("%+v", s.Gadget)
	}
	stop()
	if ops := p.fs.take(); len(ops) != 0 {
		t.Fatalf("changed USB with -gadget off: %v", ops)
	}
	if after := p.state(t); !maps.Equal(after, before) {
		t.Fatal("gadget changed")
	}
}

func TestRunRestoresUSBBeforeReturning(t *testing.T) {
	p := newFakePhone(t, "uac2")
	before := p.state(t)
	c := defaults()
	c.gadget, c.requests = "auto", 32
	fastGadgets(t)
	base, stop := startRun(t, c, p.env)
	for deadline := time.Now().Add(5 * time.Second); getStatus(t, base).Gadget.Active != "uac2"; time.Sleep(60 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("not set up")
		}
	}
	if !slices.Contains(p.fs.take(), "functions/uac2.pcm/req_number=32") {
		t.Fatal("-gadget-requests did not reach the function")
	}
	// A slow restore: run must not return before it has finished.
	p.fs.delay.Store(int64(20 * time.Millisecond))
	stop()
	if after := p.state(t); !maps.Equal(after, before) {
		t.Fatalf("after run returned:\n%v\nwant:\n%v", after, before)
	}
}

func TestRunWakeLock(t *testing.T) {
	p := newFakePhone(t)
	dir := t.TempDir()
	read := func(f string) string {
		b, _ := os.ReadFile(filepath.Join(dir, f))
		return string(b)
	}
	clear := func() {
		for _, f := range []string{"wake_lock", "wake_unlock"} {
			must(t, os.WriteFile(filepath.Join(dir, f), nil, 0o644))
		}
	}
	waitFor := func(f string) {
		t.Helper()
		for deadline := time.Now().Add(3 * time.Second); read(f) != "pcm-bridge\n"; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s holds %q", f, read(f))
			}
		}
	}
	stream := func(base string) io.Closer {
		t.Helper()
		res, err := http.Get(base + "/v1/pcm")
		must(t, err)
		if _, err := io.ReadFull(res.Body, make([]byte, 4096)); err != nil {
			t.Fatal(err)
		}
		return res.Body
	}
	clear()
	c := defaults()
	c.sysPower = dir
	base, stop := startRun(t, c, p.env)
	body := stream(base)
	stop()
	body.Close()
	if read("wake_lock")+read("wake_unlock") != "" {
		t.Fatal("touched the wake lock without -wake-lock")
	}

	c.wakeLock = true
	base, stop = startRun(t, c, p.env)
	waitFor("wake_unlock") // a predecessor's lock is released at start
	clear()
	body = stream(base)
	defer body.Close()
	waitFor("wake_lock")
	stop() // with the client still reading
	if read("wake_unlock") != "pcm-bridge\n" {
		t.Fatal("lock not released before run returned")
	}
}

func waitStatus(t *testing.T, base string, what string, ok func(statusReport) bool) statusReport {
	t.Helper()
	for deadline := time.Now().Add(12 * time.Second); ; time.Sleep(60 * time.Millisecond) {
		if s := getStatus(t, base); ok(s) {
			return s
		}
		if time.Now().After(deadline) {
			t.Fatalf("status never showed %s: %+v", what, getStatus(t, base))
		}
	}
}

func hasMessage(s statusReport, code string) bool {
	return slices.ContainsFunc(s.Messages, func(m message) bool { return m.Code == code })
}

// The phone trial: file transfer chosen while the speaker runs. The status
// shows the port as it is within about a second, and the daemon stands back.
func TestRunFollowsAndroidUSBMode(t *testing.T) {
	quietLog(t)
	p := newFakePhone(t, "uac1spk")
	c := defaults()
	c.gadget = "auto"
	fastGadgets(t)
	base, stop := startRun(t, c, p.env)
	defer stop()
	waitStatus(t, base, "the speaker", func(s statusReport) bool { return s.Gadget.Active == "uac1spk" && s.Gadget.Applied == "uac1spk" })
	p.android(t, "mtp")
	start := time.Now()
	waitStatus(t, base, "file transfer on the port", func(s statusReport) bool {
		return s.Gadget.Active == "none" && slices.Equal(s.Gadget.Functions, []string{"ffs.adb", "mtp.gs0"})
	})
	if took := time.Since(start); took > 1500*time.Millisecond {
		t.Errorf("the status took %v to show the change", took)
	}
	s := waitStatus(t, base, "the stand-back message", func(s statusReport) bool { return hasMessage(s, "usb_mode_other") })
	if s.Gadget.Applied != "none" || s.Gadget.Reapplies != 0 {
		t.Fatalf("%+v", s.Gadget)
	}
	p.android(t, "adb")
	waitStatus(t, base, "the speaker back", func(s statusReport) bool { return s.Gadget.Active == "uac1spk" && !hasMessage(s, "usb_mode_other") })
}

func TestRunStopsCleanlyWhenUSBIsStuck(t *testing.T) {
	quietLog(t)
	saved := usbDeadline
	usbDeadline = 100 * time.Millisecond
	t.Cleanup(func() { usbDeadline = saved })
	p := newFakePhone(t, "uac2")
	c := defaults()
	c.gadget = "auto"
	fastGadgets(t)
	base, stop := startRun(t, c, p.env)
	waitStatus(t, base, "the speaker", func(s statusReport) bool { return s.Gadget.Applied == "uac2" })
	block(t, p.fs)
	waitStatus(t, base, "the stall", func(s statusReport) bool { return hasMessage(s, "usb_stuck") })
	start := time.Now()
	stop()
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("stopping took %v", took)
	}
}

// A getprop that never returns: run's deadline lets the daemon set up USB
// without properties, only one getprop is ever started, and a stop is quick.
func TestRunGetpropDeadline(t *testing.T) {
	quietLog(t)
	saved := propsDeadline
	propsDeadline = 100 * time.Millisecond
	t.Cleanup(func() { propsDeadline = saved })
	p := newFakePhone(t, "uac2")
	var calls atomic.Int32
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	p.env.props = func() map[string]string {
		calls.Add(1)
		<-release
		return nil
	}
	c := defaults()
	c.gadget = "auto"
	fastGadgets(t)
	base, stop := startRun(t, c, p.env)
	waitStatus(t, base, "the speaker", func(s statusReport) bool { return s.Gadget.Applied == "uac2" })
	start := time.Now()
	stop()
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("stopping took %v", took)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("%d getprop calls started while the first never returned", n)
	}
}

// -wait: 40 ms unless the queue holds less (never below 20 ms); a value given
// outside 20 ms to the queue is refused.
func TestWaitFlag(t *testing.T) {
	for _, tc := range []struct {
		requests int
		wait     time.Duration
		set      bool
		want     time.Duration
		bad      bool
	}{
		{64, 0, false, 40 * time.Millisecond, false},
		{30, 0, false, 30 * time.Millisecond, false},
		{16, 0, false, 20 * time.Millisecond, false},
		{64, 64 * time.Millisecond, true, 64 * time.Millisecond, false},
		{64, 65 * time.Millisecond, true, 0, true},
		{64, 19 * time.Millisecond, true, 0, true},
		{16, 20 * time.Millisecond, true, 20 * time.Millisecond, false},
		{16, 21 * time.Millisecond, true, 0, true},
	} {
		c := defaults()
		c.kind, c.requests, c.waitSet = "alsa", tc.requests, tc.set
		if tc.set {
			c.wait = tc.wait
		}
		c.deriveBuffers()
		c.deriveWait()
		err := c.validate()
		if tc.bad != (err != nil) || !tc.bad && c.wait != tc.want {
			t.Errorf("%d requests, -wait %v (given %t): %v, %v", tc.requests, tc.wait, tc.set, c.wait, err)
		}
	}
}
