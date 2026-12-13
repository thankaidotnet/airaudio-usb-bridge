//go:build linux

package main

import "syscall"

// signalThread sends sig to thread tid of process pid (tgkill); a variable,
// so that the tests can see the call.
var signalThread = func(pid, tid int, sig syscall.Signal) error {
	return syscall.Tgkill(pid, tid, sig)
}
