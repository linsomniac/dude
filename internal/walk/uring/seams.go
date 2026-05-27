//go:build linux && uring

package uring

import (
	"github.com/jafo/dude/internal/iouring"
	"github.com/jafo/dude/internal/walk/lxshared"
)

// Test seams for the uring walker — package-private variables that
// production code calls instead of the iouring / lxshared functions
// directly. Tests inject controlled errors (Probe-fail, malformed
// dirent, statx-mask-incomplete CQE) by swapping these vars (always
// via t.Cleanup to restore).
//
// AIDEV-NOTE: Walker-local seams (matching linux/seams.go) per
// PHASE_5.md § 8: bugs in one walker's tests can't pollute the other.
var (
	probeFn       = iouring.Probe
	readDirentsFn = lxshared.ReadDirents
	statAtFn      = lxshared.StatAt
)
