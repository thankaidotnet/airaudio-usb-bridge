package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The real-time alarm's look at the threads (realtimeAlarm), taken right
// after its stderr and log lines and before the stop: which of the process's
// threads used the processor in the next window (a fifth of the limit, at
// most 100 ms), from /proc/self/task, with
// their user and system time apart, the kernel function each waits in
// (wchan), the scheduler's own account (sched), and the busiest one's kernel
// stack. It names threads, not goroutines (only the dump names those). It is
// Go code like the rest: it runs in the goroutine the signal wakes (not in
// the signal handler), it allocates and sleeps, so it needs the scheduler,
// and a stop of the world that is pending holds it up too. What it cannot
// see when the spinning thread itself cannot be scheduled away is what the
// watcher (watch.go, a separate process) is for.

// procSelf is this process's /proc entry; tests point it at a fake one.
var procSelf = "/proc/self"

// threadTime is one thread's processor time as /proc tells it.
type threadTime struct {
	tid, name, state, sched string
	run                     time.Duration // schedstat's run time, or user and system time
	user, system            time.Duration // stat's utime and stime (ticks of 10 ms)
}

// clockTick is the kernel's tick for utime and stime: 100 a second (CLK_TCK
// on the test phone, and on Android at large).
const clockTick = 10 * time.Millisecond

// readThreads lists the threads under dir/task (dir a process's /proc
// entry); nil when there is no such directory, as off Linux.
func readThreads(dir string) []threadTime {
	out, _ := readThreadsErr(dir)
	return out
}

// readThreadsErr is readThreads with the error of reading dir/task: the
// watcher takes only "not there" for the end of a process.
func readThreadsErr(dir string) ([]threadTime, error) {
	tasks, err := os.ReadDir(filepath.Join(dir, "task"))
	if err != nil {
		return nil, err
	}
	out := make([]threadTime, 0, len(tasks))
	for _, task := range tasks {
		if th, ok := readThread(filepath.Join(dir, "task", task.Name()), task.Name()); ok {
			out = append(out, th)
		}
	}
	return out, nil
}

// readThread reads one thread's stat (and schedstat, when there is one).
func readThread(base, tid string) (threadTime, bool) {
	stat, err := os.ReadFile(filepath.Join(base, "stat"))
	if err != nil {
		return threadTime{}, false
	}
	th, ok := parseStat(string(stat))
	if !ok {
		return threadTime{}, false
	}
	th.tid = tid
	if ss, err := os.ReadFile(filepath.Join(base, "schedstat")); err == nil {
		if ns, err := strconv.ParseInt(strings.Fields(string(ss) + " x")[0], 10, 64); err == nil {
			th.run = time.Duration(ns)
		}
	}
	return th, true
}

// parseStat reads the fields of a /proc stat line that the look and the
// watcher use: the name (between the first '(' and the last ')'), the state,
// utime and stime, rt_priority and policy.
func parseStat(s string) (threadTime, bool) {
	open, end := strings.IndexByte(s, '('), strings.LastIndexByte(s, ')')
	if open < 0 || end < open {
		return threadTime{}, false
	}
	f := strings.Fields(s[end+1:])
	if len(f) < 39 {
		return threadTime{}, false
	}
	utime, err1 := strconv.ParseInt(f[11], 10, 64)
	stime, err2 := strconv.ParseInt(f[12], 10, 64)
	if err1 != nil || err2 != nil {
		return threadTime{}, false
	}
	th := threadTime{name: s[open+1 : end], state: f[0], sched: schedName(f[38], f[37]),
		user: time.Duration(utime) * clockTick, system: time.Duration(stime) * clockTick}
	th.run = th.user + th.system
	return th, true
}

func schedName(policy, prio string) string {
	switch policy {
	case "1":
		return "FIFO " + prio
	case "2":
		return "RR " + prio
	case "3":
		return "BATCH"
	case "5":
		return "IDLE"
	case "6":
		return "DEADLINE"
	default:
		return "OTHER"
	}
}

// used is a thread's processor time between two looks.
type used struct {
	threadTime
	run, user, system time.Duration
}

// busiest orders the threads by the processor time they used between two
// looks, the busiest first.
func busiest(before, after []threadTime) []used {
	was := make(map[string]threadTime, len(before))
	for _, th := range before {
		was[th.tid] = th
	}
	u := make([]used, 0, len(after))
	for _, th := range after {
		w := was[th.tid]
		u = append(u, used{th, th.run - w.run, th.user - w.user, th.system - w.system})
	}
	sort.SliceStable(u, func(i, j int) bool { return u[i].run > u[j].run })
	return u
}

// threadReport writes what the look saw: the three busiest threads, each
// with its run, user and system time in the window, its wchan and its sched
// (at most 1 KiB), then the busiest one's kernel stack (root only, at most
// 2 KiB).
func threadReport(w io.Writer, dir string, before, after []threadTime, window time.Duration) {
	u := busiest(before, after)
	if len(u) > 3 {
		u = u[:3]
	}
	fmt.Fprintf(w, "threads by processor time in %v:\n", window)
	for _, x := range u {
		base := filepath.Join(dir, "task", x.tid)
		fmt.Fprintf(w, "thread %s (%s) %s, %s: %.1f ms (user %.0f ms, system %.0f ms), wchan %s\n", x.tid, x.name, x.state, x.sched,
			x.run.Seconds()*1000, x.user.Seconds()*1000, x.system.Seconds()*1000, strings.TrimSpace(readCapped(filepath.Join(base, "wchan"), 128)))
		if sched := readCapped(filepath.Join(base, "sched"), 1024); sched != "" {
			io.WriteString(w, sched)
			if !strings.HasSuffix(sched, "\n") {
				io.WriteString(w, "\n")
			}
		}
	}
	if len(u) > 0 {
		if stack := readCapped(filepath.Join(dir, "task", u[0].tid, "stack"), 2048); stack != "" {
			io.WriteString(w, "kernel stack of thread "+u[0].tid+":\n"+stack)
			if !strings.HasSuffix(stack, "\n") {
				io.WriteString(w, "\n")
			}
		}
	}
}

// readCapped reads at most limit bytes of a file; "" when it cannot.
func readCapped(path string, limit int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	b, _ := io.ReadAll(io.LimitReader(f, limit))
	return string(b)
}

// threadLook takes two looks window apart and writes the report to w.
// Nothing off Linux.
func threadLook(w io.Writer, window time.Duration) {
	before := readThreads(procSelf)
	if before == nil {
		return
	}
	time.Sleep(window)
	threadReport(w, procSelf, before, readThreads(procSelf), window)
}
