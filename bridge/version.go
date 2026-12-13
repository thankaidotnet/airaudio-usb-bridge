package main

import (
	_ "embed"
	"strings"
)

// The one place the version lives. module/build.sh reads the same file.
//
//go:embed VERSION
var versionFile string

var version = strings.TrimSpace(versionFile)
