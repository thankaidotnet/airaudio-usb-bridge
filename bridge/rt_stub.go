//go:build !linux || (!arm64 && !amd64)

package main

import (
	"errors"
	"os/exec"
	"time"
)

func realtime(int) error {
	return errors.New("real-time scheduling requires 64-bit Linux")
}

func limitRealtime(time.Duration) error {
	return errors.New("RLIMIT_RTTIME requires 64-bit Linux")
}

func unlimitRealtime() error { return nil }

func startChild(cmd *exec.Cmd) error {
	return startVia(func(job func() error) error { return job() }, cmd, nil)
}
