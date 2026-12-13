package main

import (
	"errors"
	"log"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"
)

var errStuck = errors.New("the phone's USB settings stopped answering")

// Normal operations take microseconds; a bind or an unbind milliseconds.
// Tests shorten these.
var (
	usbDeadline   = 5 * time.Second
	propsDeadline = 6 * time.Second // getprop's own context gives up after 5
)

// boundedFS gives every operation on configfs and /sys/class/udc a
// deadline. In Go a goroutine stuck in a system call cannot be cancelled:
// the call keeps its thread until the kernel lets go. So each operation runs
// on one worker goroutine and the caller waits at most limit for it, the
// wait for the worker included. An operation that does not return in time
// is left to the worker, and from then on every call fails at once with
// errStuck: nothing more goes into a kernel interface that has stopped
// answering, at most one thread stays blocked, and the callers carry on and
// can shut down.
type boundedFS struct {
	fs    configFS
	limit time.Duration
	jobs  chan func()
	stuck atomic.Pointer[string] // the operation that did not return
}

func newBoundedFS(fs configFS, limit time.Duration) *boundedFS {
	b := &boundedFS{fs: fs, limit: limit, jobs: make(chan func())}
	go func() {
		for job := range b.jobs {
			job()
		}
	}()
	return b
}

// Stuck names the operation that did not return, or is empty.
func (b *boundedFS) Stuck() string {
	if s := b.stuck.Load(); s != nil {
		return *s
	}
	return ""
}

func bounded[T any](b *boundedFS, what string, op func() (T, error)) (T, error) {
	var zero T
	if b.stuck.Load() != nil {
		return zero, errStuck
	}
	type result struct {
		v   T
		err error
	}
	done := make(chan result, 1) // the worker never waits for an abandoned caller
	timer := time.NewTimer(b.limit)
	defer timer.Stop()
	// A job taken while the worker was blocked runs after the stall was
	// declared, so it looks at the flag first.
	job := func() {
		if b.stuck.Load() != nil {
			done <- result{zero, errStuck}
			return
		}
		v, err := op()
		done <- result{v, err}
	}
	select {
	case b.jobs <- job:
	case <-timer.C:
		return zero, b.fail(what)
	}
	select {
	case r := <-done:
		return r.v, r.err
	case <-timer.C:
		return zero, b.fail(what)
	}
}

func (b *boundedFS) fail(what string) error {
	if b.stuck.CompareAndSwap(nil, &what) {
		log.Printf("USB: %s did not return within %v; the bridge leaves USB alone from now on", what, b.limit)
	}
	return errStuck
}

type none struct{}

func (b *boundedFS) Mkdir(p string) error {
	_, err := bounded(b, "mkdir "+p, func() (none, error) { return none{}, b.fs.Mkdir(p) })
	return err
}

func (b *boundedFS) Rmdir(p string) error {
	_, err := bounded(b, "rmdir "+p, func() (none, error) { return none{}, b.fs.Rmdir(p) })
	return err
}

func (b *boundedFS) Symlink(target, link string) error {
	_, err := bounded(b, "symlink "+link, func() (none, error) { return none{}, b.fs.Symlink(target, link) })
	return err
}

func (b *boundedFS) Remove(p string) error {
	_, err := bounded(b, "remove "+p, func() (none, error) { return none{}, b.fs.Remove(p) })
	return err
}

func (b *boundedFS) Write(p, value string) error {
	_, err := bounded(b, "write "+p, func() (none, error) { return none{}, b.fs.Write(p, value) })
	return err
}

func (b *boundedFS) Read(p string) (string, error) {
	return bounded(b, "read "+p, func() (string, error) { return b.fs.Read(p) })
}

func (b *boundedFS) ReadDir(p string) ([]os.DirEntry, error) {
	return bounded(b, "read directory "+p, func() ([]os.DirEntry, error) { return b.fs.ReadDir(p) })
}

func (b *boundedFS) Readlink(p string) (string, error) {
	return bounded(b, "readlink "+p, func() (string, error) { return b.fs.Readlink(p) })
}

func (b *boundedFS) Exists(p string) bool {
	ok, _ := bounded(b, "stat "+p, func() (bool, error) { return b.fs.Exists(p), nil })
	return ok
}

// boundedProps gives getprop a deadline. exec's context can kill the child,
// but Wait still waits for a child stuck in the kernel, so the call itself is
// left behind after limit. One call runs at a time: a caller that comes while
// one is out waits for that call and shares its answer, until that call's own
// deadline. A call past its deadline (stuck) gives "no properties" at once to
// every caller until it returns, which the callers handle. (Until 0.5.0 a
// second caller got "no properties" at once even from a call that was merely
// under way: at start the report's first read lost to the gadget manager's
// and said "unknown".)
func boundedProps(props func() map[string]string, limit time.Duration) func() map[string]string {
	type call struct {
		done     chan struct{}
		m        map[string]string
		deadline time.Time
	}
	var (
		mu     sync.Mutex
		out    *call
		warned atomic.Bool
	)
	return func() map[string]string {
		mu.Lock()
		c := out
		if c == nil {
			c = &call{done: make(chan struct{}), deadline: time.Now().Add(limit)}
			out = c
			go func() {
				m := props()
				mu.Lock()
				c.m = m
				out = nil
				mu.Unlock()
				close(c.done)
			}()
		}
		mu.Unlock()
		wait := time.Until(c.deadline)
		if wait <= 0 {
			return nil
		}
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-c.done:
			return c.m
		case <-timer.C:
			if warned.CompareAndSwap(false, true) {
				log.Printf("getprop did not return within %v; going on without system properties", limit)
			}
			return nil
		}
	}
}

// startVia starts cmd through run, the child starter, which can give up
// waiting while the start is still queued or under way. A child that starts
// after its caller gave up would have nobody to stop it or wait for it, so
// it is killed and reaped at once; one that started just before the caller
// gave up is handed over as started. started, if not nil, runs after each
// start.
func startVia(run func(job func() error) error, cmd *exec.Cmd, started func()) error {
	const waiting, gaveUp, handed = 0, 1, 2
	var state atomic.Int32
	err := run(func() error {
		if err := cmd.Start(); err != nil {
			return err
		}
		if started != nil {
			started()
		}
		if !state.CompareAndSwap(waiting, handed) {
			cmd.Process.Kill()
			go cmd.Wait()
			return errLateStart
		}
		return nil
	})
	if err != nil && !state.CompareAndSwap(waiting, gaveUp) && state.Load() == handed {
		return nil
	}
	return err
}

var errLateStart = errors.New("the child started after its caller gave up and was stopped")
