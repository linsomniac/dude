//go:build !linux

package main

import (
	"github.com/jafo/dude/internal/walk"
)

// linuxWalkerAvailable reports false on non-linux platforms.
func linuxWalkerAvailable() bool { return false }

// newLinuxWalker on non-linux returns nil. The CLI's validation in
// resolveWalker (§ 4.8) rejects --walker=linux at flag-parse time on
// non-linux, so this function is never called on the happy path. It
// exists so main.go's dispatch compiles on every GOOS — calling the
// returned nil walker will panic, so any caller MUST check
// linuxWalkerAvailable() first.
func newLinuxWalker() walk.Walker {
	return nil
}
