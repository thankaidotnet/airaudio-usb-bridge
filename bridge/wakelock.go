package main

import (
	"context"
	"log"
	"path/filepath"
)

// On battery with the screen off the phone suspended and froze the daemon.
// A kernel wake lock held while a client reads keeps it running.
type wakeLock struct {
	dir, name string // dir is /sys/power
	held      bool
	warned    bool
}

func (w *wakeLock) set(on bool) {
	if on == w.held {
		return
	}
	file := "wake_unlock"
	if on {
		file = "wake_lock"
	}
	if err := writeAttr(filepath.Join(w.dir, file), w.name); err != nil {
		if !w.warned {
			log.Printf("wake lock unavailable, the phone may sleep while streaming: %v", err)
			w.warned = true
		}
		return
	}
	w.held = on
}

// holdWakeLock follows the /v1/pcm client until ctx ends, then releases the lock.
func holdWakeLock(ctx context.Context, r *ring, dir string, done chan<- struct{}) {
	defer close(done)
	w := wakeLock{dir: dir, name: "pcm-bridge"}
	// A process that was killed or crashed cannot release its lock. Release
	// it once here; the kernel refuses a name it does not hold, which is fine.
	_ = writeAttr(filepath.Join(dir, "wake_unlock"), w.name)
	defer w.set(false)
	for {
		w.set(r.snapshot().client == attached)
		select {
		case <-ctx.Done():
			return
		case <-r.clientChanged:
		}
	}
}
