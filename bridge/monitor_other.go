//go:build !linux

package main

import "os/exec"

const fionread = 0x4004667f // FIONREAD on macOS and the BSDs

// playerAttrs: without Linux's parent-death signal the player relies on the
// end of its stdin alone.
func playerAttrs(*exec.Cmd) {}
