//go:build linux

package main

import (
	"os/exec"
	"syscall"
)

const fionread = 0x541b // FIONREAD (TIOCINQ) on every Linux architecture Android uses

// playerAttrs has the kernel kill the player when the thread that started
// it ends. Players start from the child starter's locked thread, which lives
// as long as the daemon, so a daemon killed hard takes its player with it.
// The player also ends by itself at the end of its stdin.
func playerAttrs(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
}
