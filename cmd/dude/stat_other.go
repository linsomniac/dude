//go:build !unix

package main

import "io/fs"

// platformStat stub for non-unix (Windows). Phase 1 is unix-only;
// stdlib walker panics on Windows via internal/walk/stdlib/stat_other.go,
// so this stub never returns ok=true.
func platformStat(fi fs.FileInfo) (dev, ino uint64, rawBlocks int64, size int64, ok bool) {
	return 0, 0, 0, fi.Size(), false
}
