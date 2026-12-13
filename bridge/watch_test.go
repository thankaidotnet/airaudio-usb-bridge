package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeProc is a fake /proc with one daemon's threads, vmstat, interrupts and
// sysrq-trigger, whose counters the test moves on.
type fakeProc struct {
	t    *testing.T
	root string
	run  map[string]time.Duration // per tid of the current pid
	pid  int
}

func newFakeProc(t *testing.T, pid int, tids ...string) *fakeProc {
	p := &fakeProc{t: t, root: filepath.Join(t.TempDir(), "proc"), run: map[string]time.Duration{}, pid: pid}
	must(t, os.MkdirAll(p.root, 0o700))
	must(t, os.WriteFile(filepath.Join(p.root, "sysrq-trigger"), nil, 0o600))
	for _, tid := range tids {
		p.set(tid, "S", 0)
	}
	p.counters(0)
	return p
}

// set gives a thread its state and adds d to its run time (all of it user
// time, in ticks of 10 ms, and in schedstat's nanoseconds).
func (p *fakeProc) set(tid, state string, d time.Duration) {
	p.run[tid] += d
	must(p.t, os.MkdirAll(filepath.Join(p.root, fmt.Sprint(p.pid)), 0o700))
	must(p.t, os.WriteFile(filepath.Join(p.root, fmt.Sprint(p.pid), "comm"), []byte("pcm-bridge\n"), 0o600))
	base := filepath.Join(p.root, fmt.Sprint(p.pid), "task", tid)
	ticks := int64(p.run[tid] / clockTick)
	writeFakeTask(p.t, base, tid, fmt.Sprintf("%d 1 (pcm-bridge) %s", ticks, state))
	must(p.t, os.WriteFile(filepath.Join(base, "schedstat"), []byte(fmt.Sprintf("%d 0 1\n", p.run[tid].Nanoseconds())), 0o600))
	for file, text := range map[string]string{"wchan": "0", "syscall": "running", "sched": "pcm-bridge (" + tid + ", #threads: 3)\nse.nr_migrations : 2\n", "stack": "[<0>] el0_svc_handler+0x34/0x80\n"} {
		must(p.t, os.WriteFile(filepath.Join(base, file), []byte(text), 0o600))
	}
}

// counters writes vmstat and interrupts as they are n seconds in.
func (p *fakeProc) counters(n int) {
	vm := fmt.Sprintf("nr_free_pages 1000\nallocstall_normal %d\npgscan_direct %d\ncompact_stall 0\npswpin 0\npswpout 0\npgfault 99\n", 3*n, 40*n)
	must(p.t, os.WriteFile(filepath.Join(p.root, "vmstat"), []byte(vm), 0o600))
	irq := fmt.Sprintf("           CPU0       CPU1\n 12: %d %d GICv3 27 Level arch_timer\nIPI0: %d 0 Rescheduling interrupts\nERR: 0\n", 100*n, 100*n, 7*n)
	must(p.t, os.WriteFile(filepath.Join(p.root, "interrupts"), []byte(irq), 0o600))
}

func listWatchFiles(t *testing.T, dir string) (spin, exit []string) {
	entries, err := os.ReadDir(dir)
	must(t, err)
	for _, e := range entries {
		n := e.Name()
		switch {
		case strings.HasSuffix(n, "-exit.log"):
			exit = append(exit, n)
		case strings.HasPrefix(n, "watch-") && strings.HasSuffix(n, ".log"):
			spin = append(spin, n)
		}
	}
	sort.Strings(spin)
	sort.Strings(exit)
	return
}

// The watcher on a fake /proc: a thread at 40 % of a processor is no spin;
// one in state R at 55 % for 200 ms is, and once per daemon the watcher saves
// what it saw (every thread's stat with user and system time, wchan,
// syscall, sched and stack; the samples; vmstat and interrupts changes over
// the last second), asks the kernel for every processor's backtrace and adds
// the kernel log. When the daemon's pid disappears it saves the end, with
// the exit code the boot service wrote; a new daemon (a new pid in the pid
// file) is watched afresh. The newest five of each kind of file are kept.
func TestWatcherFakeProc(t *testing.T) {
	dir := t.TempDir()
	p := newFakeProc(t, 4242, "4242", "4250", "4251")
	clock := time.Date(2026, 12, 13, 7, 51, 50, 0, time.UTC)
	var out bytes.Buffer
	dmesgs := 0
	w := &watcher{dir: dir, proc: p.root, now: func() time.Time { return clock }, sleep: func(d time.Duration) { clock = clock.Add(d) },
		dmesg: func() string { dmesgs++; return "[ 9.0] sysrq: Show backtrace of all active CPUs\n" }, sysrq: sysrqWrite, out: &out}
	must(t, os.WriteFile(filepath.Join(dir, "pcm-bridge.pid"), []byte("4242\n"), 0o600))
	for i := 0; i < 6; i++ { // older files of both kinds
		must(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("watch-2020010%d-000000.000.log", i)), nil, 0o600))
		must(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("watch-2020010%d-000000.000-exit.log", i)), nil, 0o600))
	}
	tickAt := func() { // the counters move on each whole second
		if clock.Nanosecond() == 0 {
			p.counters(clock.Second())
		}
		w.tick()
		clock = clock.Add(watchEvery)
	}
	step := func(spinner string, share float64) {
		p.set(spinner, "R", time.Duration(share*float64(watchEvery)))
		p.set("4251", "S", time.Millisecond)
		tickAt()
	}
	var signalled []string
	signalThread = func(pid, tid int, sig syscall.Signal) error {
		signalled = append(signalled, fmt.Sprintf("%d %d %v", pid, tid, sig))
		return nil
	}
	defer func() { signalThread = savedSignalThread }()
	for i := 0; i < 30; i++ { // three seconds at 40 % of a processor
		step("4250", 0.4)
	}
	for i := 0; i < 5; i++ { // all of one, but not running (as read): no spin either
		p.set("4250", "S", watchEvery)
		tickAt()
	}
	if spin, _ := listWatchFiles(t, dir); len(spin) != 6 {
		t.Fatalf("a thread at 40 %% of a processor, or one not in state R, was taken for a spin: %v %v", spin, signalled)
	}
	for i := 0; i < 5; i++ { // idle, so that the next span holds only what follows
		p.set("4250", "S", 0)
		tickAt()
	}
	for i := 0; i < 8; i++ { // just over half of a processor: a spin
		step("4250", 0.55)
	}
	spin, exit := listWatchFiles(t, dir)
	if len(spin) != 5 || len(exit) != 6 || strings.HasPrefix(spin[4], "watch-2020") {
		t.Fatalf("files %v, %v", spin, exit)
	}
	text, _ := os.ReadFile(filepath.Join(dir, spin[4]))
	sysrq, _ := os.ReadFile(filepath.Join(p.root, "sysrq-trigger"))
	for _, want := range []string{
		"pcm-bridge watcher, 2026-12-13 07:51:", ": thread 4250 (pcm-bridge) of pid 4242 ran 110 ms of the last 200 ms, state R\n",
		"== every thread of pid 4242\n", "-- thread 4250 (pcm-bridge) R, FIFO 10: user ", "wchan: 0\n", "syscall: running\n",
		"sched:\npcm-bridge (4250, #threads: 3)\nse.nr_migrations : 2\n", "stack: [<0>] el0_svc_handler+0x34/0x80\n", "-- thread 4251 (pcm-bridge) S",
		"== samples, every 100ms, last 2s", "4250 R 55 (", "== /proc/vmstat changes over the last second\nallocstall_normal +3 ",
		"pgscan_direct +40 ", "== /proc/interrupts changes over the last second (largest first)\n12: +200 GICv3 27 Level arch_timer\nIPI0: +7 Rescheduling interrupts\n",
		"== echo l > /proc/sysrq-trigger: done", "sysrq: Show backtrace of all active CPUs",
		"== SIGQUIT to thread 4250 of pid 4242: sent; the goroutines, the spinning one first, are in the daemon's stderr (killed-stderr.log)\n",
	} {
		if !strings.Contains(string(text), want) {
			t.Errorf("the file lacks %q:\n%s", want, text)
		}
	}
	if strings.TrimSpace(string(sysrq)) != "l" || strings.Contains(string(text), "pgfault") {
		t.Errorf("sysrq %q", sysrq)
	}
	// The signal goes to the spinning thread, once, after the thread files
	// and the samples and before the slower rest.
	quit, samples, vm := strings.Index(string(text), "== SIGQUIT"), strings.Index(string(text), "== samples"), strings.Index(string(text), "== /proc/vmstat")
	if strings.Join(signalled, ",") != "4242 4250 quit" || quit < samples || quit > vm || !strings.Contains(string(text), "-- thread 4251") || strings.Index(string(text), "-- thread 4251") > quit {
		t.Errorf("signals %q; SIGQUIT at %d, samples at %d, vmstat at %d", signalled, quit, samples, vm)
	}
	saved := spin[4]
	for i := 0; i < 5; i++ { // spinning on: no second file for this daemon
		step("4250", 1)
	}
	if spin, _ := listWatchFiles(t, dir); spin[4] != saved || strings.Count(out.String(), "of pid 4242 ran") != 1 {
		t.Fatal("a second file for the same daemon:", spin, out.String())
	}

	// The daemon ends: the boot service writes its code a little later; an
	// older daemon's line is there before.
	must(t, os.WriteFile(filepath.Join(dir, "pcm-bridge.exit"), []byte("4241 9\n"), 0o600))
	must(t, os.RemoveAll(filepath.Join(p.root, "4242")))
	sleeps := 0
	w.sleep = func(d time.Duration) {
		clock = clock.Add(d)
		if sleeps++; sleeps == 3 {
			must(t, os.WriteFile(filepath.Join(dir, "pcm-bridge.exit"), []byte("4242 137\n"), 0o600))
		}
	}
	w.tick()
	reads := dmesgs
	for i := 0; i < 20; i++ { // nothing more for a pid already saved
		clock = clock.Add(watchEvery)
		w.tick()
	}
	if dmesgs != reads || strings.Count(out.String(), "pid 4242 ended") != 1 {
		t.Fatalf("the end was saved again: %d more reads of the kernel log\n%s", dmesgs-reads, out.String())
	}
	_, exit = listWatchFiles(t, dir)
	text, _ = os.ReadFile(filepath.Join(dir, exit[len(exit)-1]))
	if len(exit) != 5 || !strings.Contains(string(text), ": pid 4242 ended; the boot service saw exit code 137\n") ||
		!strings.Contains(string(text), "4250 R 100 (") || strings.Contains(string(text), "== every thread") || strings.Contains(string(text), "sysrq-trigger") {
		t.Fatalf("exit files %v:\n%s", exit, text)
	}

	// A new daemon: watched afresh.
	p.pid = 5000
	p.run = map[string]time.Duration{}
	p.set("5000", "S", 0)
	must(t, os.WriteFile(filepath.Join(dir, "pcm-bridge.pid"), []byte("5000\n"), 0o600))
	before := watchFilesLast(t, dir)
	for i := 0; i < 6; i++ {
		step("5000", 1)
	}
	if after := watchFilesLast(t, dir); after == before || !strings.Contains(out.String(), "thread 5000 (pcm-bridge) of pid 5000 ran") {
		t.Fatalf("the new daemon's spin was not saved: %s", out.String())
	}

	// By hand, with a pid given that is not there (yet): no end, the watch
	// goes on.
	_, exit = listWatchFiles(t, dir)
	h := &watcher{dir: dir, proc: p.root, given: 9999, now: w.now, sleep: w.sleep, dmesg: w.dmesg, out: &out}
	if h.tick() || h.tick() {
		t.Fatal("a pid given by hand that was never there ended the watch")
	}
	if _, now := listWatchFiles(t, dir); now[len(now)-1] != exit[len(exit)-1] {
		t.Fatalf("an end saved for a pid never there: %v", now)
	}
	// By hand, with a pid given: the watch ends when that pid has ended.
	g := &watcher{dir: dir, proc: p.root, given: 5000, now: w.now, sleep: w.sleep, dmesg: w.dmesg, out: &out}
	if g.tick() {
		t.Fatal("ended while the pid runs")
	}
	must(t, os.RemoveAll(filepath.Join(p.root, "5000")))
	if !g.tick() {
		t.Fatal("did not end with its pid")
	}
}

func watchFilesLast(t *testing.T, dir string) string {
	spin, _ := listWatchFiles(t, dir)
	return spin[len(spin)-1]
}

// One watcher at a time: with the lock held, another returns 0 at once.
// The file cap holds.
func TestWatcherLockAndCap(t *testing.T) {
	dir := t.TempDir()
	f, err := os.OpenFile(filepath.Join(dir, "watch.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	must(t, err)
	defer f.Close()
	must(t, syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB))
	ended := make(chan int, 1)
	go func() { ended <- runWatcher(dir, os.Getpid(), "", false) }()
	select {
	case code := <-ended:
		if code != 0 {
			t.Fatalf("a second watcher ended with %d", code)
		}
	case <-time.After(time.Second):
		t.Fatal("a second watcher ran on although the lock is held") // it is left running: the test binary ends anyway
	}
	// The module switched off or removed in Magisk: the watch ends at once.
	f.Close()
	for _, file := range []string{"remove", "disable"} {
		module := t.TempDir()
		must(t, os.WriteFile(filepath.Join(module, file), nil, 0o600))
		go func() { ended <- runWatcher(dir, os.Getpid(), module, false) }()
		select {
		case code := <-ended:
			if code != 0 {
				t.Fatalf("a watcher with the module's %s file ended with %d", file, code)
			}
		case <-time.After(time.Second):
			t.Fatalf("a watcher ran on with the module's %s file", file)
		}
	}
	if watchPriority != 20 || watchRTLimit != 200*time.Millisecond || dmesgDeadline != 2*time.Second || sysrqDeadline != 12*time.Second {
		t.Fatalf("priority %d, limit %v, dmesg %v, sysrq %v", watchPriority, watchRTLimit, dmesgDeadline, sysrqDeadline)
	}
	var b bytes.Buffer
	cw := &capWriter{w: &b, left: 10}
	fmt.Fprint(cw, "0123456789abc")
	fmt.Fprint(cw, "more")
	if b.String() != "0123456789\n(the file is full)\n" || watchFileLimit != 512<<10 {
		t.Fatalf("%q", b.String())
	}
}

// What a pid file can say: a pid never seen alive is not an end; a process
// that is no pcm-bridge is not followed; a followed daemon that is no longer
// a pcm-bridge (its pid used again) has ended; a /proc entry that cannot be
// read for a moment is not an end; a clean stop (0) or a settings restart (75)
// saves no file, any other end does, once; a file of the same name is never
// written over.
func TestWatcherPidFile(t *testing.T) {
	dir := t.TempDir()
	p := newFakeProc(t, 6000, "6000", "6001")
	clock := time.Date(2026, 12, 13, 9, 46, 40, 0, time.UTC)
	var out bytes.Buffer
	w := &watcher{dir: dir, proc: p.root, now: func() time.Time { return clock }, sleep: func(d time.Duration) { clock = clock.Add(d) },
		dmesg: func() string { return "" }, out: &out}
	signalThread = func(pid, tid int, sig syscall.Signal) error { return nil }
	defer func() { signalThread = savedSignalThread }()
	tick := func(n int) {
		for i := 0; i < n; i++ {
			w.tick()
			clock = clock.Add(watchEvery)
		}
	}
	pidFile := func(pid int) {
		must(t, os.WriteFile(filepath.Join(dir, "pcm-bridge.pid"), []byte(fmt.Sprint(pid)), 0o600))
	}
	exitFile := func(line string) { must(t, os.WriteFile(filepath.Join(dir, "pcm-bridge.exit"), []byte(line), 0o600)) }
	files := func() int { spin, exit := listWatchFiles(t, dir); return len(spin) + len(exit) }

	pidFile(5999) // from before: no such process
	tick(5)
	if files() != 0 || w.pid != 0 {
		t.Fatal("a pid never seen alive was taken for an end")
	}
	must(t, os.WriteFile(filepath.Join(p.root, "6000", "comm"), []byte("other\n"), 0o600))
	pidFile(6000)
	for i := 0; i < 6; i++ { // spinning, but no pcm-bridge
		p.set("6001", "R", watchEvery)
		must(t, os.WriteFile(filepath.Join(p.root, "6000", "comm"), []byte("other\n"), 0o600))
		tick(1)
	}
	if files() != 0 || len(w.samples) != 0 {
		t.Fatal("a process that is no pcm-bridge was followed")
	}
	must(t, os.WriteFile(filepath.Join(p.root, "6000", "comm"), []byte("pcm-bridge\n"), 0o600))
	tick(3)
	if len(w.samples) == 0 {
		t.Fatal("the pcm-bridge was not followed")
	}
	// Not readable for a moment: not an end.
	task := filepath.Join(p.root, "6000", "task")
	must(t, os.Chmod(task, 0))
	tick(3)
	must(t, os.Chmod(task, 0o700))
	if files() != 0 || w.lastDead != 0 {
		t.Fatal("an unreadable /proc entry was taken for the end")
	}
	// Its pid used again by another process: the end, with its code.
	exitFile("6000 137")
	must(t, os.WriteFile(filepath.Join(p.root, "6000", "comm"), []byte("toybox\n"), 0o600))
	tick(1)
	if _, exit := listWatchFiles(t, dir); len(exit) != 1 {
		t.Fatalf("the end of a followed pid used again was not saved: %v", exit)
	}
	// Clean ends save nothing.
	for _, tc := range []struct {
		pid  int
		code string
	}{{6100, "0"}, {6200, "75"}} {
		p.pid = tc.pid
		p.set(fmt.Sprint(tc.pid), "S", 0)
		pidFile(tc.pid)
		tick(3)
		exitFile(fmt.Sprintf("%d %s", tc.pid, tc.code))
		must(t, os.RemoveAll(filepath.Join(p.root, fmt.Sprint(tc.pid))))
		tick(2)
	}
	if _, exit := listWatchFiles(t, dir); len(exit) != 1 || !strings.Contains(out.String(), "pid 6200 ended with exit code 75; nothing saved") {
		t.Fatalf("clean ends saved files: %v\n%s", exit, out.String())
	}
	// A file of the same name is never written over.
	p.pid = 6300
	p.set("6300", "S", 0)
	pidFile(6300)
	tick(2)
	name := filepath.Join(dir, "watch-"+clock.Format("20060102-150405.000")+".log")
	must(t, os.WriteFile(name, []byte("keep"), 0o600))
	w.saveSpin("by hand", "", true, "")
	if b, _ := os.ReadFile(name); string(b) != "keep" || !strings.Contains(out.String(), "file exists") {
		t.Fatalf("a file was written over: %q\n%s", b, out.String())
	}
}

var savedSignalThread = signalThread

// The processors' backtraces: WATCH_SYSRQ=off (-watch-sysrq=false) leaves
// them out; a request that fails, or a write the kernel holds longer than
// the deadline (here a pipe nobody reads), is noted and the file goes on.
func TestWatcherSysrq(t *testing.T) {
	if newWatcher(t.TempDir(), 0, "", false).sysrq != nil || newWatcher(t.TempDir(), 0, "", true).sysrq == nil {
		t.Fatal("-watch-sysrq is not what the watcher does")
	}
	dir := t.TempDir()
	p := newFakeProc(t, 7100, "7100")
	clock := time.Date(2026, 12, 13, 9, 46, 40, 0, time.UTC)
	var log bytes.Buffer
	asked := ""
	w := &watcher{dir: dir, proc: p.root, now: func() time.Time { return clock }, sleep: func(d time.Duration) { clock = clock.Add(d) },
		dmesg: func() string { return "the kernel log\n" }, out: &log, pid: 7100,
		sysrq: func(path string) error { asked = path; return fmt.Errorf("exit status 1") }}
	w.saveSpin("by hand", "", true, "")
	spin, _ := listWatchFiles(t, dir)
	text, _ := os.ReadFile(filepath.Join(dir, spin[0]))
	if asked != filepath.Join(p.root, "sysrq-trigger") || !strings.Contains(string(text), "== echo l > /proc/sysrq-trigger: failed or did not finish within 12s\n\n== the end of the kernel log\nthe kernel log\n") {
		t.Fatalf("asked %q:\n%s", asked, text)
	}

	fifo := filepath.Join(t.TempDir(), "sysrq-trigger")
	must(t, syscall.Mkfifo(fifo, 0o600))
	saved := sysrqDeadline
	defer func() { sysrqDeadline = saved }()
	sysrqDeadline = 300 * time.Millisecond
	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- sysrqWrite(fifo) }()
	select {
	case err := <-done:
		if took := time.Since(start); err == nil || took > 2*time.Second {
			t.Fatalf("a write that does not finish: %v after %v", err, took)
		}
	case <-time.After(3 * time.Second):
		if r, err := os.OpenFile(fifo, os.O_RDONLY|syscall.O_NONBLOCK, 0); err == nil {
			defer r.Close() // lets the writer go
		}
		t.Fatal("a write that does not finish held the watcher for 3 s")
	}
}

// The kernel log: at most its last 32 KiB, and a dmesg that does not end is
// given up on after 2 s (and 1 s for its output, even while a child of it
// holds the output open). The per-thread files in a
// watcher's file are capped at 2 KiB each.
func TestWatcherCaps(t *testing.T) {
	saved := dmesgCommand
	defer func() { dmesgCommand = saved }()
	dmesgCommand = []string{"sh", "-c", `i=0; while [ $i -lt 2000 ]; do echo "[ $i.0] line $i of the kernel log, long enough to fill the buffer"; i=$((i+1)); done`}
	out := dmesgTail()
	if len(out) != 32<<10 || !strings.HasSuffix(out, "line 1999 of the kernel log, long enough to fill the buffer\n") {
		t.Fatalf("%d bytes, ending %q", len(out), out[max(0, len(out)-80):])
	}
	// sh stays (a command follows) and its child holds the output open after
	// sh is killed at the deadline: only WaitDelay ends the wait for it.
	dmesgCommand = []string{"sh", "-c", "sleep 6; echo never"}
	start := time.Now()
	out = dmesgTail()
	if took := time.Since(start); took > 4*time.Second || !strings.HasPrefix(out, "(dmesg: ") {
		t.Fatalf("a dmesg that does not end: %q after %v", out, took)
	}

	dir := t.TempDir()
	p := newFakeProc(t, 7000, "7000")
	must(t, os.WriteFile(filepath.Join(p.root, "7000", "task", "7000", "stack"), []byte(strings.Repeat("S", 5000)), 0o600))
	clock := time.Date(2026, 12, 13, 9, 46, 40, 0, time.UTC)
	var log bytes.Buffer
	w := &watcher{dir: dir, proc: p.root, now: func() time.Time { return clock }, sleep: func(d time.Duration) { clock = clock.Add(d) },
		dmesg: func() string { return "" }, out: &log, pid: 7000}
	w.saveSpin("by hand", "", true, "")
	spin, _ := listWatchFiles(t, dir)
	text, _ := os.ReadFile(filepath.Join(dir, spin[0]))
	if n := strings.Count(string(text), "S"); n < 2048 || n > 2048+40 || !strings.Contains(string(text), "switched off (WATCH_SYSRQ=off)") {
		t.Fatalf("%d bytes of a 5000-byte stack in the file:\n%.300s", n, text)
	}
}
