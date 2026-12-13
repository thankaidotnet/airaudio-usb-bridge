//go:build !linux

package main

import (
	"errors"
	"os"
)

func systemGadgetEnv() gadgetEnv {
	return gadgetEnv{
		udcDir:      "/sys/class/udc",
		modulesDir:  "/sys/module",
		osRelease:   "/proc/sys/kernel/osrelease",
		fs:          osFS{},
		props:       func() map[string]string { return nil },
		root:        os.Geteuid() == 0,
		unsupported: errors.New("USB speaker mode needs Linux (Android)"),
	}
}
