//go:build linux

package linux

import (
	"github.com/jafo/dude/internal/walk/lxshared"
)

// Test seams for the linux walker — package-private variables that
// production code calls instead of the lxshared functions directly.
// Tests inject malformed buffers or controlled errors by swapping
// these vars (always via t.Cleanup to restore).
//
// AIDEV-NOTE: Phase 5 M1 fixup. Codex flagged that exposing the seams
// as exported lxshared globals couples the linux + uring walker tests
// through one mutable variable; bugs in one test could pollute the
// other. Each walker owns its own seams; lxshared exposes only the
// underlying ReadDirents / StatAt functions.
var (
	readDirentsFn = lxshared.ReadDirents
	statAtFn      = lxshared.StatAt
)
