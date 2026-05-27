//go:build !unix

package stdlib

import "io/fs"

// statInfo panics on non-unix platforms (Windows). Phase 1 documents Linux as
// primary and macOS as best-effort (both unix). Returning zeros here would
// silently mis-account every file as (Dev=0, Ino=0) — Phase 1's dedup
// (SPEC § 3.2) would then collapse unrelated inodes, and disk-mode
// accounting (SPEC § 3.1) would report 0 bytes for every entry. Panicking
// makes the unsupported-platform failure obvious instead of corrupting
// output.
func statInfo(fi fs.FileInfo) (dev, ino uint64, nlink uint32, blocks int64, ok bool) {
	_ = fi
	panic("dude/internal/walk/stdlib: statInfo is not implemented on non-unix platforms; Phase 1 targets unix (linux, darwin) — Windows is best-effort and not supported")
}
