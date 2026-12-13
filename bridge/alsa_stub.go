//go:build !linux || (!arm64 && !amd64)

package main

import (
	"errors"
	"time"
)

func openALSA(config) (source, error) {
	return nil, errors.New("ALSA requires 64-bit Linux (arm64 or amd64)")
}

const traceClockName = "process_elapsed_ns"

var processStart = time.Now()

func traceTime() (int64, error) { return time.Since(processStart).Nanoseconds(), nil }
