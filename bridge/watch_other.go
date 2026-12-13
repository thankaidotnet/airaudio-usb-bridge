//go:build !linux

package main

import (
	"errors"
	"syscall"
)

// signalThread: a thread cannot be signalled on its own here.
var signalThread = func(pid, tid int, sig syscall.Signal) error {
	return errors.New("tgkill is Linux only")
}
