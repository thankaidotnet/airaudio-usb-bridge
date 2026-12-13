//go:build linux && (arm64 || amd64)

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	schedOther       = 0
	schedFIFO        = 1
	schedResetOnFork = 0x40000000
	rlimitRTTime     = 15 // RLIMIT_RTTIME on every Linux architecture
)

// realtime asks for SCHED_FIFO on every thread of the process. A thread the
// Go runtime starts later inherits the policy from the thread that creates
// it. The phone's kernel turns the request into SCHED_RR at the same
// priority, which serves as well here.
//
// Why every thread, measured on the phone with tools/usb_stress_check.sh
// (ten seconds of noise from the Mac through USB, compared sample by sample,
// eight busy shell loops on the phone):
//   - only the capture thread real-time (0.1.1 to 0.1.3): 39 ms lost in
//     9 events, 36 ms in 6 events, one run damaged in its first 20 ms;
//   - every thread real-time: 12 ms, 12 ms, 0, 4 ms;
//   - either, phone idle: nothing lost.
//
// The losses happen before the daemon's ring (its counters did not move), on
// the USB side, whose event handling runs at normal priority on this phone.
// Why the daemon's own threads change them is not known.
//
// Earlier, at normal priority, a busy phone delayed the capture read past the
// 20 ms the kernel buffers: ten overruns in 21 minutes with AirAudio encoding
// for five speakers, none in the next 8 minutes at real-time priority.
//
// The flag SCHED_RESET_ON_FORK is not used here: the kernel applies it to
// every new task, threads included, so each thread the runtime starts later
// would run at normal priority. Child processes start from childThread
// instead, which carries the flag.
//
// It is all or nothing: if any thread cannot be raised, every thread is put
// back to normal scheduling (always allowed) before it returns the error.
func realtime(priority int) error {
	if err := setEveryThread(schedFIFO, priority); err != nil {
		if back := setEveryThread(schedOther, 0); back != nil {
			return fmt.Errorf("%w; putting the threads back failed too (%v): %w", err, back, errStillRealtime)
		}
		return err
	}
	return nil
}

func setEveryThread(policy, priority int) error {
	param := struct{ priority int32 }{int32(priority)}
	// Two passes: a thread started during the first pass by a thread that was
	// not converted yet is caught by the second.
	for pass := 0; pass < 2; pass++ {
		threads, err := os.ReadDir("/proc/self/task")
		if err != nil {
			return err
		}
		for _, thread := range threads {
			tid, err := strconv.Atoi(thread.Name())
			if err != nil {
				continue
			}
			_, _, errno := syscall.Syscall(syscall.SYS_SCHED_SETSCHEDULER,
				uintptr(tid), uintptr(policy), uintptr(unsafe.Pointer(&param)))
			if errno != 0 && !errors.Is(errno, syscall.ESRCH) {
				return fmt.Errorf("thread %d: %w", tid, errno)
			}
		}
	}
	return nil
}

// limitRealtime sets RLIMIT_RTTIME: how long a real-time thread may run
// without blocking. Past soft the kernel sends SIGXCPU, which the daemon
// turns into a clean stop; at hard (twice soft) it kills the process. The
// kernel also logs "RT Watchdog Timeout". Children inherit the limit, which
// does not matter at normal priority.
func limitRealtime(soft time.Duration) error {
	us := uint64(soft / time.Microsecond)
	return syscall.Setrlimit(rlimitRTTime, &syscall.Rlimit{Cur: us, Max: 2 * us})
}

// unlimitRealtime lifts the limit again (raising the hard limit needs root,
// which the daemon has whenever it could set real-time priority at all).
func unlimitRealtime() error {
	return syscall.Setrlimit(rlimitRTTime, &syscall.Rlimit{Cur: ^uint64(0), Max: ^uint64(0)})
}

// childThread starts every child process of the daemon (only getprop so
// far). Its goroutine is locked to one thread that carries
// SCHED_RESET_ON_FORK, so the kernel starts every child at normal priority
// whatever the daemon's threads run at. Being locked, the thread never
// creates the runtime's threads: Go hands that to its template thread.
type childThread struct {
	once sync.Once
	jobs chan func()
}

var (
	children        childThread
	childrenStarted atomic.Uint64 // processes started through startChild, for the tests
)

// childDeadline bounds the wait for the child thread and for a start.
const childDeadline = 5 * time.Second

func (c *childThread) run(job func() error) error {
	c.once.Do(func() {
		c.jobs = make(chan func())
		go func() {
			runtime.LockOSThread()
			for job := range c.jobs {
				// Set the flag again before each child, in case a call of
				// realtime cleared it in the meantime.
				resetOnFork()
				job()
			}
		}()
	})
	done := make(chan error, 1) // the thread never waits for a caller that gave up
	timer := time.NewTimer(childDeadline)
	defer timer.Stop()
	select {
	case c.jobs <- func() { done <- job() }:
	case <-timer.C:
		return errors.New("the child thread is busy")
	}
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return errors.New("starting a child process did not finish")
	}
}

// resetOnFork keeps the calling thread's policy and priority and adds
// SCHED_RESET_ON_FORK.
func resetOnFork() {
	p, _, errno := syscall.RawSyscall(syscall.SYS_SCHED_GETSCHEDULER, 0, 0, 0)
	if errno != 0 {
		return
	}
	var param struct{ priority int32 }
	if _, _, errno := syscall.RawSyscall(syscall.SYS_SCHED_GETPARAM, 0, uintptr(unsafe.Pointer(&param)), 0); errno != 0 {
		return
	}
	policy := int(p) &^ schedResetOnFork
	syscall.RawSyscall(syscall.SYS_SCHED_SETSCHEDULER, 0, uintptr(policy|schedResetOnFork), uintptr(unsafe.Pointer(&param)))
}

// startChild starts cmd from childThread; a start that comes after the
// caller gave up is stopped (startVia).
func startChild(cmd *exec.Cmd) error {
	return startVia(children.run, cmd, func() { childrenStarted.Add(1) })
}
