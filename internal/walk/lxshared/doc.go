//go:build linux

// Package lxshared hosts pure-function helpers shared between the
// Phase 4 linux walker (internal/walk/linux) and the Phase 5 io_uring
// walker (internal/walk/uring). The linux walker was Phase 4's
// canonical implementation; in Phase 5 the same per-entry primitives
// (dirent parsing, statx mask + validation, FileInfo adapter, kind
// classification, byte accounting) serve both walkers.
//
// Walker-receiver methods (handleOpenErr, handleReaddirErr,
// classifyMetadataErr, pushSubdirs, sendBatch) stay per-walker because
// they thread per-walker callback fields and per-walker state. This
// package is exclusively the pure-function surface.
//
// AIDEV-NOTE: Phase 5 extraction. The linux walker's behavior is
// byte-identical before and after — the cross-walker conformance
// matrix in cmd/dude/e2e_test.go (Phase 4 M5) is the regression gate.
// Symbol renames are all exports of previously-package-private names;
// no semantic changes. The one substantive API change is ParseDirents
// (see dirent.go) which now exposes bytesConsumed and returns nil
// instead of io.EOF on yield-false, so the uring walker can resume
// parsing within one getdents buffer across multiple batches.
package lxshared
