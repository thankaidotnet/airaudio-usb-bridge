package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The watcher, `pcm-bridge -watch`: a separate process that the boot service
// starts next to the daemon and keeps running. It shares nothing with the
// daemon's Go runtime, so it still runs when the daemon cannot: when a
// daemon thread spins and the daemon's own alarm cannot run or be scheduled
// in time (seen on the test phone: a kill by the real-time limit left no
// line at all). At real-time priority 20, above the daemon's 10, with
// its own limit on real-time running, it reads the daemon's threads from
// /proc every 100 ms. When a daemon thread in state R uses at least half of
// a processor for at least 200 ms it saves, once per daemon, a file
// watch-<time>.log in its directory: every daemon thread's stat (user and
// system time apart), sched, wchan, syscall and kernel stack; the last 2 s of
// samples; then it sends SIGQUIT to that thread, so that Go writes the
// spinning goroutine's stack to the daemon's stderr (saveSpin); then
// /proc/vmstat changes over the last second (direct reclaim, compaction,
// swap) and /proc/interrupts changes; then it asks the kernel
// for a backtrace of every processor (`echo l > /proc/sysrq-trigger`) and
// adds the end of the kernel log. When the daemon's pid disappears it saves
// watch-<time>-exit.log the same way: the last 2 s of samples, the changes,
// the kernel log, and the exit code the boot service saw. The newest 5 of
// each kind are kept, each at most watchFileLimit. Besides that one SIGQUIT it
// changes nothing in the daemon (no demotion), and the daemon does not depend
// on it.

const (
	watchEvery     = 100 * time.Millisecond
	watchSpan      = 200 * time.Millisecond // how long a thread must spin
	watchShare     = 0.5                    // of a processor, in that span
	watchKeep      = 2 * time.Second        // samples kept for the file
	watchFiles     = 5                      // files kept of each kind
	watchFileLimit = 512 << 10
	watchPriority  = 20
	watchRTLimit   = 200 * time.Millisecond
)

// watcher holds the state of one watch; its outside world is in fields so
// that the tests can give it a fake /proc and a fake clock.
type watcher struct {
	dir    string              // where it writes, and where the boot service leaves the pid and exit files
	proc   string              // /proc
	given  int                 // a pid given by hand (-watch-pid); 0: the pid file's
	module string              // the module's directory: its disable or remove file ends the watch; "" none
	now    func() time.Time    //
	sleep  func(time.Duration) //
	dmesg  func() string       // the end of the kernel log
	sysrq  func(string) error  // asks the kernel for every processor's backtrace; nil: switched off
	out    io.Writer           // its own log lines

	pid      int        // the daemon being watched, 0 none
	samples  []sample   // the last watchKeep of samples, oldest first
	vm, irq  []snapshot // once a second, the last three
	spun     bool       // the file for this pid is written
	lastDead int        // the last pid whose end was saved
}

type sample struct {
	at      time.Time
	threads []threadTime
}

type snapshot struct {
	at     time.Time
	counts map[string]int64
	labels map[string]string
}

func newWatcher(dir string, pid int, module string, sysrq bool) *watcher {
	w := &watcher{dir: dir, proc: "/proc", given: pid, module: module, now: time.Now, sleep: time.Sleep, dmesg: dmesgTail, out: os.Stderr}
	if sysrq {
		w.sysrq = sysrqWrite
	}
	return w
}

// watchSpinForTest makes the watcher spin once it is set up: the on-phone
// test of its own limit (TestWatcherStopsAtItsLimit) sets it.
var watchSpinForTest bool

// runWatcher is `pcm-bridge -watch`. It returns its exit status: 0 when
// another watcher runs already (the boot service then tries again later),
// when the module is switched off or removed in Magisk, or when the pid given
// by hand has ended and its file is saved.
func runWatcher(dir string, pid int, module string, sysrq bool) int {
	log.SetFlags(log.Ldate | log.Ltime)
	lock, err := os.OpenFile(filepath.Join(dir, "watch.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		log.Printf("watcher: %v", err)
		return 1
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		log.Printf("watcher: another watcher runs already (%v)", err)
		return 0
	}
	xcpu := make(chan os.Signal, 1)
	signal.Notify(xcpu, syscall.SIGXCPU)
	go func() {
		<-xcpu
		log.Printf("watcher: it ran %v without pausing itself; it stops", watchRTLimit)
		os.Exit(3)
	}()
	if err := limitRealtime(watchRTLimit); err != nil {
		log.Printf("watcher: normal priority, the real-time limit could not be set: %v", err)
	} else if err := realtime(watchPriority); err != nil {
		log.Printf("watcher: normal priority: %v", err)
	}
	log.Printf("watcher: %s", ownScheduling("/proc/self"))
	if watchSpinForTest {
		for {
		}
	}
	w := newWatcher(dir, pid, module, sysrq)
	log.Printf("watcher: watching %s every %v, sysrq %t", w.target(), watchEvery, sysrq)
	for {
		if w.switchedOff() {
			log.Printf("watcher: the module is switched off or removed in Magisk; it stops")
			return 0
		}
		if done := w.tick(); done {
			return 0
		}
		w.sleep(watchEvery)
	}
}

// ownScheduling says how the watcher runs: its policy and priority, and its
// limit on real-time running, from /proc (the on-phone test checks them).
func ownScheduling(self string) string {
	stat, _ := os.ReadFile(filepath.Join(self, "stat"))
	th, ok := parseStat(string(stat))
	policy := "unknown"
	if ok {
		policy = th.sched
	}
	limit := "unknown"
	limits, _ := os.ReadFile(filepath.Join(self, "limits"))
	for _, line := range strings.Split(string(limits), "\n") {
		if strings.HasPrefix(line, "Max realtime timeout") {
			limit = strings.Join(strings.Fields(strings.TrimPrefix(line, "Max realtime timeout")), " ")
		}
	}
	return "scheduling " + policy + "; real-time timeout " + limit
}

// switchedOff: the module's disable or remove file exists.
func (w *watcher) switchedOff() bool {
	if w.module == "" {
		return false
	}
	for _, f := range []string{"disable", "remove"} {
		if _, err := os.Stat(filepath.Join(w.module, f)); err == nil {
			return true
		}
	}
	return false
}

func (w *watcher) target() string {
	if w.given > 0 {
		return "pid " + strconv.Itoa(w.given)
	}
	return "the pid in " + filepath.Join(w.dir, "pcm-bridge.pid")
}

// tick takes one sample; true when the pid given by hand has ended.
func (w *watcher) tick() bool {
	now := w.now()
	pid := w.given
	if pid == 0 {
		b, _ := os.ReadFile(filepath.Join(w.dir, "pcm-bridge.pid"))
		pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	// A pid from the file is followed only while it is a pcm-bridge: the file
	// may be older than the pid (one from before the last start, or used
	// again by another process). One that was followed and is no longer a
	// pcm-bridge has ended.
	gone := false
	if w.given == 0 && pid > 0 {
		if comm := strings.TrimSpace(readCapped(filepath.Join(w.proc, strconv.Itoa(pid), "comm"), 64)); comm != "pcm-bridge" {
			if pid == w.pid && len(w.samples) > 0 {
				gone = true
			} else {
				pid = 0
			}
		}
	}
	if pid != w.pid {
		w.pid, w.samples, w.spun = pid, w.samples[:0], false
	}
	if pid <= 0 || pid == w.lastDead {
		return false
	}
	w.everySecond(now)
	threads, err := readThreadsErr(filepath.Join(w.proc, strconv.Itoa(pid)))
	if gone {
		err = fs.ErrNotExist
	}
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return false // not readable just now: not the end
		}
		if len(w.samples) > 0 { // it was there: it ended
			w.ended(pid)
			w.lastDead = pid
		}
		return w.given > 0 && w.lastDead == pid
	}
	w.samples = append(w.samples, sample{now, threads})
	for len(w.samples) > 1 && now.Sub(w.samples[0].at) > watchKeep {
		w.samples = w.samples[1:]
	}
	if !w.spun {
		if th, ran, span, ok := w.spinning(); ok {
			w.spun = true
			w.saveSpin(fmt.Sprintf("thread %s (%s) of pid %d ran %.0f ms of the last %.0f ms, state %s", th.tid, th.name, pid,
				ran.Seconds()*1000, span.Seconds()*1000, th.state), "", true, th.tid)
		}
	}
	return false
}

// spinning finds a thread in state R that used at least watchShare of a
// processor over the newest samples spanning at least watchSpan.
func (w *watcher) spinning() (threadTime, time.Duration, time.Duration, bool) {
	n := len(w.samples)
	if n < 2 {
		return threadTime{}, 0, 0, false
	}
	last := w.samples[n-1]
	var from *sample
	for i := n - 2; i >= 0; i-- {
		if last.at.Sub(w.samples[i].at) >= watchSpan {
			from = &w.samples[i]
			break
		}
	}
	if from == nil {
		return threadTime{}, 0, 0, false
	}
	span := last.at.Sub(from.at)
	was := make(map[string]time.Duration, len(from.threads))
	for _, th := range from.threads {
		was[th.tid] = th.run
	}
	for _, th := range last.threads {
		before, ok := was[th.tid]
		if ran := th.run - before; ok && th.state == "R" && float64(ran) >= watchShare*float64(span) {
			return th, ran, span, true
		}
	}
	return threadTime{}, 0, 0, false
}

// everySecond reads /proc/vmstat and /proc/interrupts once a second.
func (w *watcher) everySecond(now time.Time) {
	if n := len(w.vm); n > 0 && now.Sub(w.vm[n-1].at) < time.Second {
		return
	}
	w.vm = keep3(w.vm, snapshot{now, readVMStat(filepath.Join(w.proc, "vmstat")), nil})
	counts, labels := readInterrupts(filepath.Join(w.proc, "interrupts"))
	w.irq = keep3(w.irq, snapshot{now, counts, labels})
}

func keep3(s []snapshot, x snapshot) []snapshot {
	s = append(s, x)
	if len(s) > 3 {
		s = s[1:]
	}
	return s
}

// vmKeys are the /proc/vmstat counters the files show: direct reclaim,
// compaction stalls, swap.
var vmKeys = []string{"allocstall", "pgscan_direct", "compact_stall", "pswpin", "pswpout"}

func readVMStat(path string) map[string]int64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	m := map[string]int64{}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		for _, k := range vmKeys {
			if strings.HasPrefix(f[0], k) {
				if v, err := strconv.ParseInt(f[1], 10, 64); err == nil {
					m[f[0]] = v
				}
			}
		}
	}
	return m
}

// readInterrupts sums each line of /proc/interrupts over the processors.
func readInterrupts(path string) (map[string]int64, map[string]string) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, nil
	}
	counts, labels := map[string]int64{}, map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || !strings.HasSuffix(f[0], ":") {
			continue
		}
		var sum int64
		i := 1
		for ; i < len(f); i++ {
			v, err := strconv.ParseInt(f[i], 10, 64)
			if err != nil {
				break
			}
			sum += v
		}
		counts[f[0]] = sum
		labels[f[0]] = strings.Join(f[i:], " ")
	}
	return counts, labels
}

// since is the newest snapshot at least a second old, or the oldest kept.
func since(s []snapshot, now time.Time) (snapshot, bool) {
	for i := len(s) - 1; i >= 0; i-- {
		if now.Sub(s[i].at) >= time.Second {
			return s[i], true
		}
	}
	if len(s) > 0 {
		return s[0], true
	}
	return snapshot{}, false
}

// save writes one file. With live set (a thread spins) it adds each
// thread's files and the processors' backtraces from the kernel.
func (w *watcher) save(why, suffix string, live bool) {
	w.saveSpin(why, suffix, live, "")
}

// saveSpin is save; with spinner set (a live save), after every thread's
// files and the samples it sends SIGQUIT to that thread (tgkill): the kernel
// then delivers it to that thread, Go's own handler runs there in user space
// and writes the stack of the goroutine that spins, with the others', to the
// daemon's stderr, and the daemon exits with status 2. The boot service keeps
// that stderr (killed-stderr.log). The slower rest (the processors'
// backtraces, the kernel log) comes after, so that the signal comes well
// before the kernel's kill at twice the real-time limit.
func (w *watcher) saveSpin(why, suffix string, live bool, spinner string) {
	now := w.now()
	name := filepath.Join(w.dir, "watch-"+now.Format("20060102-150405.000")+suffix+".log")
	f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		fmt.Fprintf(w.out, "watcher: %v\n", err)
		return
	}
	cw := &capWriter{w: f, left: watchFileLimit}
	fmt.Fprintf(cw, "pcm-bridge watcher, %s: %s\n", now.Format("2006-01-02 15:04:05.000 MST"), why)
	if live {
		fmt.Fprintf(cw, "\n== every thread of pid %d\n", w.pid)
		w.threadFiles(cw)
	}
	fmt.Fprintf(cw, "\n== samples, every %v, last %v: tid state run ms (user, system) since the sample before\n", watchEvery, watchKeep)
	w.writeSamples(cw)
	if spinner != "" {
		tid, _ := strconv.Atoi(spinner)
		if err := signalThread(w.pid, tid, syscall.SIGQUIT); err != nil {
			fmt.Fprintf(cw, "\n== SIGQUIT to thread %s of pid %d: %v\n", spinner, w.pid, err)
		} else {
			fmt.Fprintf(cw, "\n== SIGQUIT to thread %s of pid %d: sent; the goroutines, the spinning one first, are in the daemon's stderr (killed-stderr.log)\n", spinner, w.pid)
		}
	}
	fmt.Fprintf(cw, "\n== /proc/vmstat changes over the last second\n")
	w.writeVMStat(cw, now)
	fmt.Fprintf(cw, "\n== /proc/interrupts changes over the last second (largest first)\n")
	w.writeInterrupts(cw, now)
	if live {
		switch {
		case w.sysrq == nil:
			fmt.Fprintf(cw, "\n== echo l > /proc/sysrq-trigger: switched off (WATCH_SYSRQ=off)\n")
		case w.sysrq(filepath.Join(w.proc, "sysrq-trigger")) != nil:
			fmt.Fprintf(cw, "\n== echo l > /proc/sysrq-trigger: failed or did not finish within %v\n", sysrqDeadline)
		default:
			fmt.Fprintf(cw, "\n== echo l > /proc/sysrq-trigger: done; the backtraces are in the kernel log below\n")
			w.sleep(300 * time.Millisecond)
		}
	}
	fmt.Fprintf(cw, "\n== the end of the kernel log\n%s", w.dmesg())
	f.Close()
	fmt.Fprintf(w.out, "watcher: %s; saved in %s\n", why, name)
	w.rotate(suffix)
}

// threadFiles writes each thread's stat (user and system time apart), sched,
// wchan, syscall and kernel stack, each at most 2 KiB.
func (w *watcher) threadFiles(cw io.Writer) {
	base := filepath.Join(w.proc, strconv.Itoa(w.pid), "task")
	tasks, _ := os.ReadDir(base)
	for _, task := range tasks {
		dir := filepath.Join(base, task.Name())
		th, _ := readThread(dir, task.Name())
		fmt.Fprintf(cw, "-- thread %s (%s) %s, %s: user %.2f s, system %.2f s\n", task.Name(), th.name, th.state, th.sched, th.user.Seconds(), th.system.Seconds())
		for _, file := range []string{"stat", "wchan", "syscall", "sched", "stack"} {
			text := strings.TrimRight(readCapped(filepath.Join(dir, file), 2048), "\n")
			if strings.Contains(text, "\n") {
				fmt.Fprintf(cw, "%s:\n%s\n", file, text)
			} else {
				fmt.Fprintf(cw, "%s: %s\n", file, text)
			}
		}
	}
}

func (w *watcher) writeSamples(cw io.Writer) {
	var prev map[string]threadTime
	for _, s := range w.samples {
		line := []string{s.at.Format("15:04:05.000")}
		for _, th := range s.threads {
			p, ok := prev[th.tid]
			if !ok {
				p = th
			}
			line = append(line, fmt.Sprintf("%s %s %.0f (%.0f, %.0f)", th.tid, th.state, (th.run-p.run).Seconds()*1000, (th.user-p.user).Seconds()*1000, (th.system-p.system).Seconds()*1000))
		}
		fmt.Fprintln(cw, strings.Join(line, "; "))
		prev = make(map[string]threadTime, len(s.threads))
		for _, th := range s.threads {
			prev[th.tid] = th
		}
	}
}

func (w *watcher) writeVMStat(cw io.Writer, now time.Time) {
	then, ok := since(w.vm, now)
	cur := readVMStat(filepath.Join(w.proc, "vmstat"))
	if !ok || cur == nil {
		fmt.Fprintln(cw, "(not readable)")
		return
	}
	keys := make([]string, 0, len(cur))
	for k := range cur {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(cw, "%s +%d (%d in all)\n", k, cur[k]-then.counts[k], cur[k])
	}
	fmt.Fprintf(cw, "over %.1f s\n", now.Sub(then.at).Seconds())
}

func (w *watcher) writeInterrupts(cw io.Writer, now time.Time) {
	then, ok := since(w.irq, now)
	cur, labels := readInterrupts(filepath.Join(w.proc, "interrupts"))
	if !ok || cur == nil {
		fmt.Fprintln(cw, "(not readable)")
		return
	}
	type d struct {
		irq string
		n   int64
	}
	var ds []d
	for k, v := range cur {
		if n := v - then.counts[k]; n != 0 {
			ds = append(ds, d{k, n})
		}
	}
	sort.Slice(ds, func(i, j int) bool { return ds[i].n > ds[j].n || ds[i].n == ds[j].n && ds[i].irq < ds[j].irq })
	if len(ds) > 40 {
		ds = ds[:40]
	}
	for _, x := range ds {
		fmt.Fprintf(cw, "%s +%d %s\n", x.irq, x.n, labels[x.irq])
	}
	fmt.Fprintf(cw, "over %.1f s\n", now.Sub(then.at).Seconds())
}

// ended saves the end of a daemon: the last samples and the exit code the
// boot service wrote to pcm-bridge.exit ("pid code"), waited for 2 s.
// A clean stop (0) or a restart for new settings (75) saves no file, so
// that such ends cannot push an abnormal one out of the five kept.
func (w *watcher) ended(pid int) {
	code := "not known"
	for i := 0; i < 20; i++ {
		b, _ := os.ReadFile(filepath.Join(w.dir, "pcm-bridge.exit"))
		if f := strings.Fields(string(b)); len(f) == 2 && f[0] == strconv.Itoa(pid) {
			code = f[1]
			break
		}
		w.sleep(watchEvery)
	}
	if code == "0" || code == "75" {
		fmt.Fprintf(w.out, "watcher: pid %d ended with exit code %s; nothing saved\n", pid, code)
		return
	}
	w.save(fmt.Sprintf("pid %d ended; the boot service saw exit code %s", pid, code), "-exit", false)
}

// rotate keeps the newest watchFiles files of one kind.
func (w *watcher) rotate(suffix string) {
	entries, _ := os.ReadDir(w.dir)
	var names []string
	for _, e := range entries {
		n := e.Name()
		if strings.HasPrefix(n, "watch-") && strings.HasSuffix(n, ".log") && strings.HasSuffix(strings.TrimSuffix(n, ".log"), "-exit") == (suffix == "-exit") {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	for len(names) > watchFiles {
		os.Remove(filepath.Join(w.dir, names[0]))
		names = names[1:]
	}
}

// capWriter writes at most left bytes, then a note, then nothing.
type capWriter struct {
	w    io.Writer
	left int
}

func (c *capWriter) Write(p []byte) (int, error) {
	if c.left <= 0 {
		return len(p), nil
	}
	n := len(p)
	if n > c.left {
		c.w.Write(p[:c.left])
		io.WriteString(c.w, "\n(the file is full)\n")
		c.left = 0
		return n, nil
	}
	c.left -= n
	_, err := c.w.Write(p)
	return n, err
}

// dmesgCommand reads the kernel log; tests put a fake in its place.
var dmesgCommand = []string{"dmesg"}

// dmesgTail is the last 32 KiB of `dmesg`, waited for at most 2 s (and its
// output for 1 s more). The child starts at normal priority (startChild).
func dmesgTail() string {
	ctx, cancel := context.WithTimeout(context.Background(), dmesgDeadline)
	defer cancel()
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, dmesgCommand[0], dmesgCommand[1:]...)
	cmd.WaitDelay = time.Second
	cmd.Stdout = &out
	err := startChild(cmd)
	if err == nil {
		err = cmd.Wait()
	}
	b := out.Bytes()
	if err != nil && len(b) == 0 {
		return fmt.Sprintf("(dmesg: %v)\n", err)
	}
	if len(b) > 32<<10 {
		b = b[len(b)-32<<10:]
	}
	return string(b)
}

const dmesgDeadline = 2 * time.Second

// sysrqDeadline: the kernel may wait 10 s for a processor that does not
// answer. A test shortens it.
var sysrqDeadline = 12 * time.Second

// sysrqWrite writes "l" to the sysrq trigger at path from a child at normal
// priority (startChild), never from the watcher's real-time threads: a
// processor that cannot take the backtrace request can hold the writer in
// the kernel for up to 10 s, where the watcher's own limit cannot act. The
// watcher waits at most sysrqDeadline.
func sysrqWrite(path string) error {
	ctx, cancel := context.WithTimeout(context.Background(), sysrqDeadline)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", `echo l > "$1"`, "sh", path)
	cmd.WaitDelay = time.Second
	if err := startChild(cmd); err != nil {
		return err
	}
	return cmd.Wait()
}
