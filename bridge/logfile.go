package main

import (
	"os"
	"runtime/debug"
	"sync"
	"time"
)

// logFile keeps the log under a size cap: past it, the file becomes
// PATH.1, replacing the previous one, and a new file starts.
type logFile struct {
	mu    sync.Mutex
	path  string
	limit int64
	size  int64
	f     *os.File
	crash bool // also send Go crash reports here

	dirty  chan struct{} // a write since the last flush to disk
	closed bool
	sync   func(*os.File) error // tests replace it
}

const logFileLimit = 1 << 20

func openLogFile(path string, limit int64, crash bool) (*logFile, error) {
	l := &logFile{path: path, limit: limit, crash: crash, dirty: make(chan struct{}, 1), sync: (*os.File).Sync}
	if err := l.open(os.O_APPEND); err != nil {
		return l, err
	}
	go l.flush()
	return l, nil
}

// flush puts the file on disk soon after a write, at most once a second,
// and never on the writer's thread, which can be the real-time capture
// thread. Without it a forced restart of the phone lost every line of the
// last minutes (seen once, when exactly those lines were needed).
func (l *logFile) flush() {
	for range l.dirty {
		l.mu.Lock()
		f, sync := l.f, l.sync
		l.mu.Unlock()
		_ = sync(f) // a file closed by rotation in the meantime just fails
		time.Sleep(time.Second)
	}
}

// syncNow puts the file on disk at once, from the caller's thread.
func (l *logFile) syncNow() {
	l.mu.Lock()
	f, sync := l.f, l.sync
	l.mu.Unlock()
	if f != nil {
		_ = sync(f)
	}
}

func (l *logFile) open(mode int) error {
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|mode, 0o644)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	l.f, l.size = f, info.Size()
	if l.crash {
		return debug.SetCrashOutput(f, debug.CrashOptions{})
	}
	return nil
}

func (l *logFile) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return 0, os.ErrClosed
	}
	if l.size > 0 && l.size+int64(len(p)) > l.limit {
		l.f.Close()
		// If the rename fails, truncating still keeps the cap.
		_ = os.Rename(l.path, l.path+".1")
		if err := l.open(os.O_TRUNC); err != nil {
			return 0, err
		}
	}
	n, err := l.f.Write(p)
	l.size += int64(n)
	select {
	case l.dirty <- struct{}{}:
	default:
	}
	return n, err
}

func (l *logFile) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	close(l.dirty)
	return l.f.Close()
}

// statsDue decides whether the periodic stats line is written: when the
// source or client changed, capture overran, the socket dropped frames, or
// the ring dropped frames under an attached client; otherwise every ten
// minutes. Frames dropped with no client attached are routine.
func statsDue(prev, cur stats, since time.Duration) bool {
	return since >= 10*time.Minute || prev.source != cur.source || prev.client != cur.client ||
		prev.overruns != cur.overruns || prev.socketDropped != cur.socketDropped ||
		(prev.client == attached && cur.client == attached && prev.dropped != cur.dropped)
}
