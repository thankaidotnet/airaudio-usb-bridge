//go:build linux

package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"time"
)

func systemGadgetEnv() gadgetEnv {
	return gadgetEnv{
		configRoots: []string{"/config/usb_gadget", "/sys/kernel/config/usb_gadget"},
		udcDir:      "/sys/class/udc",
		modulesDir:  "/sys/module",
		osRelease:   "/proc/sys/kernel/osrelease",
		fs:          osFS{},
		props:       androidProps,
		root:        os.Geteuid() == 0,
	}
}

// androidProps runs getprop with no arguments and parses every property.
// A plain Linux system without getprop gets a nil map.
func androidProps() map[string]string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/system/bin/getprop")
	cmd.WaitDelay = time.Second
	var out bytes.Buffer
	cmd.Stdout = &out
	// From the child thread, so that getprop runs at normal priority.
	if startChild(cmd) != nil || cmd.Wait() != nil {
		return nil
	}
	return parseProps(out.String())
}
