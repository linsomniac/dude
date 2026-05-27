//go:build linux && uring

package main

import (
	"github.com/jafo/dude/internal/walk"
	"github.com/jafo/dude/internal/walk/linux"
	"github.com/jafo/dude/internal/walk/uring"
)

// uringWalkerAvailable reports whether this binary was built with the
// io_uring backend (linux GOOS + -tags=uring). Returns true here;
// walker_uring_disabled.go's stub returns false on every other
// (GOOS, tag) combination.
func uringWalkerAvailable() bool { return true }

// newUringWalker constructs the Phase 5 uring walker with the Phase
// 4 linux walker as its runtime-fallback target. The CLI's
// validation in resolveWalker (PHASE_5.md § 4.14) gates --walker=
// uring / --io-uring on linux+uring builds, so this constructor is
// reached only on the happy path.
//
// AIDEV-NOTE: The fallback walker fires when iouring.Probe() returns
// false at WalkRoot start (pre-5.6 kernel without IORING_OP_STATX,
// seccomp-blocked io_uring_setup, etc.) — the uring walker delegates
// the rest of WalkRoot to the linux walker silently.
func newUringWalker() walk.Walker {
	return uring.NewWalker(linux.NewWalker())
}
