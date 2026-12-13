package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

type config struct {
	addr, kind, cards, pattern, path                 string
	rate, period, periods, device, ringMS, threshold int
	rtPriority, requests                             int
	rtLimit, wait                                    time.Duration
	probe, trace                                     bool
	surround                                         surroundTuning
	gadget, gadgetADB, logFile, kmodMarker           string
	configFile                                       string
	monitor, monitorJar                              string
	check, showVersion, wakeLock                     bool
	watch                                            bool // run as the watcher (watch.go)
	watchPid                                         int
	watchDir, watchModule                            string
	watchSysrq                                       bool
	periodsSet, ringSet, waitSet                     bool   // given on the command line, not derived
	asound, sysPower                                 string // /proc/asound and /sys/power; tests point them elsewhere
	pick                                             *cardPicker
}

func (c *config) flags(fs *flag.FlagSet) {
	fs.StringVar(&c.addr, "listen", "127.0.0.1:47000", "IPv4 loopback host and port")
	fs.StringVar(&c.kind, "source", "alsa", "alsa, tone, or file")
	fs.StringVar(&c.cards, "cards", "auto", "auto (a USB capture adapter, else the gadget card), or comma-separated card name fragments in priority order")
	fs.IntVar(&c.device, "device", 0, "ALSA capture device number on the matching card")
	fs.IntVar(&c.rate, "rate", 48000, "source sample rate in Hz")
	fs.IntVar(&c.period, "period", 240, "frames per capture period (ALSA minimum)")
	fs.IntVar(&c.periods, "periods", 4, "ALSA hardware buffer size in periods; derived from -gadget-requests for the alsa source when not given")
	fs.IntVar(&c.ringMS, "ring-ms", 40, "capture ring capacity in milliseconds; derived from the buffer for the alsa source when not given")
	fs.IntVar(&c.rtPriority, "rt-priority", 10, "real-time priority of every thread for the alsa source, 1 to 99, or 0 for normal scheduling")
	fs.DurationVar(&c.rtLimit, "rt-limit", 500*time.Millisecond, "stop the daemon when a real-time thread runs this long without pausing (killed at twice that); 0 for no limit")
	fs.StringVar(&c.pattern, "pattern", "bursts", "tone pattern: bursts or click")
	fs.StringVar(&c.path, "file", "", "path to headerless interleaved signed 16-bit little-endian stereo PCM")
	fs.BoolVar(&c.probe, "probe", false, "open ALSA, print accepted parameters and measure one second")
	fs.BoolVar(&c.trace, "trace", false, "log the first threshold crossing in each qualifying input period")
	fs.IntVar(&c.threshold, "trace-threshold", 8192, "absolute peak threshold, 1 to 32768")
	fs.Float64Var(&c.surround.rearDB, "rear-db", surround.rearDB, "5.1 rear level in dB relative to the fronts, -40 to 0")
	fs.IntVar(&c.surround.rearDelayMS, "rear-delay-ms", surround.rearDelayMS, "5.1 rear delay behind the fronts in milliseconds, 0 to 50")
	fs.Float64Var(&c.surround.subDB, "sub-db", surround.subDB, "5.1 sub level in dB relative to the fronts, -40 to 0")
	fs.StringVar(&c.gadget, "gadget", "off", "USB speaker setup: off (touch nothing), auto, uac1spk or uac2")
	fs.StringVar(&c.gadgetADB, "gadget-adb", "auto", "adb next to the speaker: auto (when USB debugging is on), keep or off")
	fs.IntVar(&c.requests, "gadget-requests", defaultRequests, "USB requests the speaker function keeps queued, 1 to 64 at the default period; each holds 1 ms of sound")
	fs.DurationVar(&c.wait, "wait", defaultWait, "how far behind real time the stream may fall for a gadget card while late sound can still arrive, before the writer pads: at least 20ms (one period and 15ms), at most what -gadget-requests holds; lowered to that when not given")
	fs.StringVar(&c.logFile, "log-file", "", "write the log to this file, capped at about 1 MiB with one previous file kept")
	fs.StringVar(&c.configFile, "config", "", "the boot service's config file: the status page then offers the speaker type and adb, and saves a change there before it restarts the bridge")
	fs.BoolVar(&c.check, "check", false, "print what this phone supports and exit")
	fs.BoolVar(&c.showVersion, "version", false, "print the version and exit")
	fs.BoolVar(&c.watch, "watch", false, "run as the watcher instead: save what a spinning daemon thread was doing (the boot service runs it)")
	fs.IntVar(&c.watchPid, "watch-pid", 0, "with -watch: the pid to watch, ending when it ends; without it, the pid in -watch-dir's pcm-bridge.pid, followed across restarts")
	fs.StringVar(&c.watchDir, "watch-dir", "/data/adb/pcm-bridge", "with -watch: where its files go, and where the boot service leaves pcm-bridge.pid and pcm-bridge.exit")
	fs.StringVar(&c.watchModule, "watch-module", "", "with -watch: the module's directory; its disable or remove file ends the watch")
	fs.BoolVar(&c.watchSysrq, "watch-sysrq", true, "with -watch: ask the kernel for every processor's backtrace when a thread spins (echo l > /proc/sysrq-trigger)")
	fs.BoolVar(&c.wakeLock, "wake-lock", false, "hold a kernel wake lock while a /v1/pcm client is attached")
	fs.StringVar(&c.kmodMarker, "kmod-marker", "", "file the boot service leaves when a kernel module load did not finish; the status reports it")
	fs.StringVar(&c.monitor, "monitor", "off", "play the USB sound on this phone's own speaker or headphones too: off or on; the status page switches it without a restart")
	fs.StringVar(&c.monitorJar, "monitor-jar", "", "the phone player for -monitor (pcm-monitor.jar); without it the option is shown as not available")
	c.asound, c.sysPower = "/proc/asound", "/sys/power"
}

func (c config) validate() error {
	switch {
	case c.rate < 8000 || c.rate > 192000:
		return errors.New("rate must be 8000 to 192000 Hz")
	case c.period < 1 || c.period > c.rate:
		return errors.New("period must be 1 frame to 1 second")
	case !c.probe && (c.kind == "file" || c.kind == "tone") && c.period*1000 < c.rate:
		return fmt.Errorf("-period for %s must be at least 1 ms (%d frames at %d Hz)", c.kind, (c.rate+999)/1000, c.rate)
	case c.periods < 2 || c.periods > 1024:
		return errors.New("periods must be 2 to 1024")
	case c.ringMS < 1 || c.ringMS > 1000:
		return errors.New("ring-ms must be 1 to 1000")
	case c.rtPriority < 0 || c.rtPriority > 99:
		return errors.New("rt-priority must be 0 to 99")
	case c.device < 0:
		return errors.New("device must be nonnegative")
	case c.threshold < 1 || c.threshold > 32768:
		return errors.New("trace-threshold must be 1 to 32768")
	case c.kind != "alsa" && c.kind != "file" && c.kind != "tone":
		return errors.New("source must be alsa, tone, or file")
	case c.kind == "file" && c.path == "":
		return errors.New("file source requires -file")
	case c.kind == "tone" && c.pattern != "bursts" && c.pattern != "click":
		return errors.New("pattern must be bursts or click")
	case (c.kind == "alsa" || c.probe) && strings.Trim(c.cards, ", \t") == "":
		return errors.New("cards needs at least one name fragment")
	case c.gadget != "off" && c.gadget != "auto" && c.gadget != "uac1spk" && c.gadget != "uac2":
		return errors.New("gadget must be off, auto, uac1spk or uac2")
	case c.gadgetADB != "auto" && c.gadgetADB != "keep" && c.gadgetADB != "off":
		return errors.New("gadget-adb must be auto, keep or off")
	case c.monitor != "off" && c.monitor != "on":
		return errors.New("monitor must be off or on")
	case c.requests < 1 || c.requests > maxGadgetRequests:
		return fmt.Errorf("gadget-requests must be 1 to %d", maxGadgetRequests)
	case c.waitSet && (c.wait < waitFloor(duration(c.period, c.rate)) || c.wait > c.waitTop()):
		return fmt.Errorf("wait must be %v to %v with %d requests at this period", waitFloor(duration(c.period, c.rate)), c.waitTop(), c.requests)
	case c.rtLimit < 0 || c.rtLimit > 0 && c.rtLimit < 100*time.Millisecond:
		return errors.New("rt-limit must be 0 (no limit) or at least 100ms")
	// Written so that NaN fails.
	case !(c.surround.rearDB >= -40 && c.surround.rearDB <= 0):
		return errors.New("rear-db must be -40 to 0")
	case !(c.surround.subDB >= -40 && c.surround.subDB <= 0):
		return errors.New("sub-db must be -40 to 0")
	case c.surround.rearDelayMS < 0 || c.surround.rearDelayMS > 50:
		return errors.New("rear-delay-ms must be 0 to 50")
	}
	if !c.probe {
		return periodFitsRing(c.period, c.rate*c.ringMS/1000)
	}
	return nil
}

// onRing lets a test reach the ring run creates; nil otherwise.
var onRing func(*ring)

// statusPerSecond bounds the status page and JSON together; the page asks once
// a second.
const statusPerSecond = 20

// slowPerSecond bounds the settings, and the report, each.
const slowPerSecond = 2

// errStillRealtime: raising failed part-way and some threads could not be
// put back to normal priority.
var errStillRealtime = errors.New("some threads may still run at real-time priority")

// errRealtimeLimit stops the daemon when a real-time thread ran past -rt-limit.
var errRealtimeLimit = errors.New("a real-time thread ran too long without pausing")

// The calls raise makes; tests replace them.
var (
	setRTLimit   = limitRealtime
	clearRTLimit = unlimitRealtime
	setRealtime  = realtime
)

// raise puts every thread at real-time priority, for the alsa source only.
// The limit that stops a thread that spins comes first, so that no thread is
// ever real-time without it. realtime is all or nothing; if it fails, the
// limit is lifted again and every thread runs at normal priority.
func (c config) raise() {
	if c.kind != "alsa" || c.rtPriority == 0 {
		return
	}
	limit := "no limit"
	if c.rtLimit > 0 {
		if err := setRTLimit(c.rtLimit); err != nil {
			log.Printf("normal scheduling for every thread: the real-time limit could not be set: %v", err)
			return
		}
		limit = fmt.Sprintf("stopped if a thread runs %v without pausing, killed at %v", c.rtLimit, 2*c.rtLimit)
	}
	if err := setRealtime(c.rtPriority); err != nil {
		if errors.Is(err, errStillRealtime) {
			// Some threads may still be real-time: the limit stays to guard them.
			log.Printf("real-time priority not set, but some threads may still have it; the limit stays: %v", err)
			return
		}
		line := "normal scheduling for every thread, real-time priority not set"
		if c.rtLimit > 0 {
			if clear := clearRTLimit(); clear != nil {
				line += fmt.Sprintf(" (the real-time limit stays set, which does nothing at normal priority: %v)", clear)
			}
		}
		log.Printf("%s: %v", line, err)
		return
	}
	log.Printf("real-time scheduling for every thread: priority %d, %s", c.rtPriority, limit)
}

// deriveBuffers sets -periods and -ring-ms from -gadget-requests for the alsa
// source, unless they were given. A burst of the whole queue (one request is
// 1 ms of sound) has to fit the ALSA buffer, or capture overruns: the buffer
// holds the queue and a quarter more, for the period being filled and the
// wake-up, and never fewer than 4 periods. The ring holds the buffer and
// 20 ms more for the writer. 16 requests give the old 4 periods and 40 ms.
// An adapter gets 4 periods all the same (openCards): it has no queue of ours.
func (c *config) deriveBuffers() {
	if c.kind != "alsa" {
		return
	}
	if !c.periodsSet {
		// Capped at what the gadget's driver takes, for periods other than 5 ms.
		c.periods = min(gadgetMaxPeriods, derivedPeriods(c.requests, duration(c.period, c.rate)))
	}
	if !c.ringSet {
		c.ringMS = int((time.Duration(c.periods)*duration(c.period, c.rate)+time.Millisecond-1)/time.Millisecond) + 20
	}
}

// waitTop is the longest useful wait: what the gadget's queue delivers late,
// and never below the floor.
func (c config) waitTop() time.Duration {
	return max(waitFloor(duration(c.period, c.rate)), time.Duration(c.requests)*time.Millisecond)
}

// deriveWait keeps the default wait within what the queue holds; a wait
// given on the command line is checked by validate instead.
func (c *config) deriveWait() {
	if !c.waitSet {
		c.wait = min(max(defaultWait, waitFloor(duration(c.period, c.rate))), c.waitTop())
	}
}

// derivedPeriods is the ALSA buffer, in periods, that holds a burst of the
// whole queue and a quarter more, never fewer than 4.
func derivedPeriods(requests int, period time.Duration) int {
	buffer := time.Duration(requests) * time.Millisecond * 5 / 4
	return max(4, int((buffer+period-1)/period))
}

// maxGadgetRequests is the queue limit at the default 5 ms period (64),
// derived from the driver's numbers rather than written down.
var maxGadgetRequests = maxRequests(240, 48000)

// maxRequests is the largest queue that works on the gadget's driver at this
// period: its derived buffer fits the driver's 16 periods, and where the
// queue sets the buffer (above the floor of 4 periods), the writer's idle
// time still covers that whole buffer, so that sound arriving late can never
// make the stream longer than real time. At 5 ms periods it is 64.
func maxRequests(period, rate int) int {
	p := duration(period, rate)
	most := 0
	for q := 1; ; q++ {
		if !queueWorks(q, p) {
			return most
		}
		most = q
	}
}

func queueWorks(requests int, period time.Duration) bool {
	n := derivedPeriods(requests, period)
	// The second condition is the old rule's (its idle time covering the
	// buffer); the writer no longer needs it, and it is kept so that the
	// limits stay where they were. At 5 ms periods it never binds.
	idle := max(minIdle, period+15*time.Millisecond+time.Duration(requests)*time.Millisecond)
	return n <= gadgetMaxPeriods && (n == 4 || idle >= time.Duration(n)*period)
}

func periodFitsRing(period, capacity int) error {
	if period > capacity {
		return fmt.Errorf("capture period needs %d frames but -ring-ms holds %d; increase -ring-ms or reduce -period", period, capacity)
	}
	return nil
}

// run serves until stop ends (main ends it on SIGINT or SIGTERM) or the
// source fails, then waits for each helper to put back what it changed.
// env is the system the gadget code reads and changes.
func run(stop context.Context, c config, env gadgetEnv) error {
	// Every USB operation and every getprop call gets a deadline.
	env.fs = newBoundedFS(env.fs, usbDeadline)
	env.props = boundedProps(env.props, propsDeadline)
	if c.showVersion {
		fmt.Println(version)
		return nil
	}
	c.deriveBuffers()
	c.deriveWait()
	if err := c.validate(); err != nil {
		return err
	}
	if c.kind == "alsa" {
		how := fmt.Sprintf("derived from %d requests", c.requests)
		if c.periodsSet || c.ringSet {
			how = "given"
		}
		log.Printf("buffer: %d periods, ring %d ms (%s)", c.periods, c.ringMS, how)
	}
	if c.logFile != "" {
		// Left open until exit, so that main's log.Fatal still reaches it.
		f, err := openLogFile(c.logFile, logFileLimit, true)
		if err != nil {
			return err
		}
		log.SetOutput(f)
		openLog.Store(f)
	}
	if c.check {
		check(env, c.asound, os.Stdout)
		return nil
	}
	surround = c.surround
	c.pick = newCardPicker()
	// Before any helper starts: threads started later inherit the priority.
	c.raise()
	if c.probe {
		return probe(c, os.Stdout)
	}
	l, err := listen(c.addr)
	if err != nil {
		return err
	}
	defer l.Close()
	log.Printf("pcm-bridge %s", version)
	r := newRing(c.rate * c.ringMS / 1000)
	r.gadgetWait = c.wait
	if onRing != nil {
		onRing(r)
	}
	h := &endpoint{r, c.rate, newFilter(c.rate, 44100)}
	ctx, cancel := context.WithCancelCause(stop)
	defer cancel(nil)
	context.AfterFunc(ctx, func() { l.Close() })
	// Each helper closes its channel once it has put back what it changed.
	var cleanups []chan struct{}
	st := &statusSource{started: time.Now(), ring: r, usb: &usbObserver{env: env}, pick: c.pick, rate: c.rate, requests: c.knownQueue(), marker: c.kmodMarker,
		pcmURL: "http://" + l.Addr().String() + "/v1/pcm?rate=44100"}
	go st.usb.look(time.Now()) // a first read of the port
	if c.gadget != "off" {
		st.gadget = newGadgetManager(env, c.gadget, c.gadgetADB, c.rate)
		st.gadget.requests = c.requests
		done := make(chan struct{})
		cleanups = append(cleanups, done)
		go st.gadget.run(ctx, done)
	}
	if c.wakeLock {
		done := make(chan struct{})
		cleanups = append(cleanups, done)
		go holdWakeLock(ctx, r, c.sysPower, done)
	}
	// Play on this phone: the player runs while the option is on; the
	// status page switches it without a restart.
	mon := newMonitor(r, c.monitorJar, c.rate, c.monitor == "on")
	if onMonitor != nil {
		onMonitor(mon)
	}
	st.monitor = mon
	{
		done := make(chan struct{})
		cleanups = append(cleanups, done)
		go mon.run(ctx, done)
	}
	go logGaps(ctx, &r.gaps)
	go func() {
		if err := capture(ctx, r, c.open, c.trace, c.threshold); err != nil {
			cancel(err)
		}
	}()
	go func() {
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		var last stats
		var logged time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-t.C:
				s := r.snapshot()
				if logged.IsZero() || statsDue(last, s, now.Sub(logged)) {
					log.Printf("stats source=%s client=%s frames_in=%d frames_out=%d frames_dropped=%d overruns=%d socket_frames_dropped=%d", s.source, s.client, s.in, s.out, s.dropped, s.overruns, s.socketDropped)
					last, logged = s, now
				}
			}
		}
	}()
	log.Printf("listening on http://%s/v1/pcm source=%s", l.Addr(), c.kind)
	log.Printf("layout 5.1 rear_db=%g rear_delay_ms=%d sub_db=%g", surround.rearDB, surround.rearDelayMS, surround.subDB)
	go st.checkMarker()
	var settings *settingsSource
	if c.configFile != "" {
		settings = newSettingsSource(c.configFile, c.gadget, c.gadgetADB, func() { cancel(errRestart) })
		settings.monitor = mon
		st.settings = true
		if st.gadget != nil {
			settings.caps = func() (*bool, *bool) { gs := st.gadget.state.Load(); return gs.uac1spk, gs.uac2 }
		}
	}
	report := &reportSource{env: env, asound: c.asound, logFile: c.logFile, settings: settings}
	if c.gadget != "off" {
		go report.learnAtStart(ctx) // the gadget manager reads the properties anyway
	}
	// No request but the stream stays open long: the headers within 5 s,
	// the whole request within 10 s, the answer within 10 s, and an idle
	// connection goes after 30 s. The stream clears its deadlines (http.go).
	server := http.Server{Handler: &site{h, st, newRateLimit(statusPerSecond), settings, report, newRateLimit(slowPerSecond), newRateLimit(slowPerSecond)},
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second,
		MaxHeaderBytes: 16384}
	err = server.Serve(l)
	if stop.Err() != nil {
		log.Print("stopping")
	}
	cancel(nil)
	for _, done := range cleanups {
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			log.Print("cleanup did not finish within 10 s")
		}
	}
	if stop.Err() != nil {
		if cause := context.Cause(stop); errors.Is(cause, errRealtimeLimit) {
			return cause
		}
		return nil
	}
	if cause := context.Cause(ctx); cause != nil && cause != context.Canceled {
		return cause
	}
	return err
}

// openLog is the log file once run has opened it, for realtimeAlarm.
var openLog atomic.Pointer[logFile]

// realtimeAlarm runs when the real-time limit's signal arrives, in the
// goroutine that signal.Notify wakes (not in the signal handler). The kernel
// kills the process at twice the limit, so what matters most comes first. In
// this order: the line at once, unbuffered, to stderr (the boot service
// keeps that file); the same line into the log file, a plain write that the
// kernel keeps even if the process is killed the next moment, without
// waiting for the disk; which threads use the processor in the next window
// (threads.go: user and system time apart, wchan, sched, the busiest one's
// kernel stack), while the one that ran without pausing is still there; the
// clean stop (stop); the log file put on disk, on a goroutine of its own, so
// that a slow disk does not hold up what follows; then which goroutines exist
// and what each was doing. Until 0.5.7 the look came before the log line and
// took 100 ms: with a limit of 100 ms the kill came before the log line and
// the dump. window and grace come from the limit (alarmTimes). The dump stops
// the world, and a thread that cannot be preempted holds that up for good,
// so it waits until the stop is through (stopped closes when run returns)
// or, when the stop is slow, until grace has passed since the stop began: a
// stop that ends quickly is never held up by it, but after such a stop the
// goroutines of capture and the writer are gone from the dump. done closes
// when the alarm is through, so that main can wait a moment for it.
func realtimeAlarm(msg string, stderr io.Writer, window, grace time.Duration, stop func(), stopped <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	io.WriteString(stderr, time.Now().Format("2006/01/02 15:04:05 ")+msg+"\n")
	log.Print(msg)
	threadLook(stderr, window)
	stop()
	timer := time.NewTimer(grace)
	defer timer.Stop()
	if f := openLog.Load(); f != nil {
		go f.syncNow() // a slow disk does not hold up the dump
	}
	select {
	case <-stopped:
	case <-timer.C:
	}
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	io.WriteString(stderr, "goroutines when the real-time limit fired:\n")
	stderr.Write(buf[:n])
}

// The alarm's look and the dump's wait for a slow stop fit in the time from
// the limit's signal to the kernel's kill, which is the limit again: the look
// a fifth of it, the wait half of it, each at most maxAlarmWait. At the
// default limit of 500 ms both are 100 ms; at the on-phone test's 100 ms the
// look is 20 ms and the wait 50 ms.
const maxAlarmWait = 100 * time.Millisecond

func alarmTimes(limit time.Duration) (window, grace time.Duration) {
	return min(limit/5, maxAlarmWait), min(limit/2, maxAlarmWait)
}

// alarmTimesFor is alarmTimes; the tests of the real main lengthen the wait.
var alarmTimesFor = alarmTimes

// alarmWait is how long main waits for the alarm to finish its dump.
var alarmWait = time.Second

// exitCode is main's exit status for what run returned: 0 for a clean stop;
// restartCode after a settings change, which service.sh restarts at once on;
// 1 for the real-time limit, once the alarm has finished (it logged the
// line already) or alarmWait has passed; 1 with the error logged otherwise.
func exitCode(err error, alarmed <-chan struct{}) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errRestart):
		log.Print(err)
		return restartCode
	case errors.Is(err, errRealtimeLimit):
		timer := time.NewTimer(alarmWait)
		defer timer.Stop()
		select {
		case <-alarmed:
		case <-timer.C:
		}
		return 1
	default:
		log.Print(err)
		return 1
	}
}

func main() {
	var c config
	c.flags(flag.CommandLine)
	flag.Parse()
	flag.Visit(func(f *flag.Flag) {
		c.periodsSet = c.periodsSet || f.Name == "periods"
		c.ringSet = c.ringSet || f.Name == "ring-ms"
		c.waitSet = c.waitSet || f.Name == "wait"
	})
	if c.watch {
		os.Exit(runWatcher(c.watchDir, c.watchPid, c.watchModule, c.watchSysrq))
	}
	signals, cancelSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancelSignals()
	stop, cancel := context.WithCancelCause(signals)
	defer cancel(nil)
	// The kernel sends SIGXCPU when a real-time thread passes -rt-limit
	// without pausing. Stop cleanly; if that does not finish before twice the
	// limit, the kernel kills the process. The boot service starts it again.
	xcpu := make(chan os.Signal, 1)
	signal.Notify(xcpu, syscall.SIGXCPU)
	alarmed := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		<-xcpu
		msg := fmt.Sprintf("a real-time thread ran for %v without pausing; stopping so that it cannot hold up the phone", c.rtLimit)
		window, grace := alarmTimesFor(c.rtLimit)
		realtimeAlarm(msg, os.Stderr, window, grace, func() { cancel(fmt.Errorf("%s: %w", msg, errRealtimeLimit)) }, stopped, alarmed)
	}()
	err := run(stop, c, systemGadgetEnv())
	close(stopped)
	if code := exitCode(err, alarmed); code != 0 {
		os.Exit(code)
	}
}
