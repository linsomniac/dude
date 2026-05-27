//go:build linux

package main

import (
	"github.com/jafo/dude/internal/walk"
	"github.com/jafo/dude/internal/walk/linux"
)

// linuxWalkerAvailable reports whether this binary was built with the
// linux walker. On linux: true; on non-linux: false (see walker_other.go).
func linuxWalkerAvailable() bool { return true }

// newLinuxWalker constructs the Linux fast-path walker. The CLI's
// wiring (perm reporter, verbose logger, broken-symlink reporter,
// cycle reporter) is layered on by the caller, identical to stdlib's
// wiring.
func newLinuxWalker() walk.Walker {
	return linux.NewWalker()
}
