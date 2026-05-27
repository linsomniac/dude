//go:build unix

package main

import (
	"io/fs"
	"syscall"
)

// platformStat extracts dev / ino / raw-st_blocks / size from an
// fs.FileInfo on unix. Returns ok=false if the underlying Sys() isn't a
// *syscall.Stat_t (defensive — should never happen on unix).
func platformStat(fi fs.FileInfo) (dev, ino uint64, rawBlocks int64, size int64, ok bool) {
	s, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, 0, fi.Size(), false
	}
	return uint64(s.Dev), uint64(s.Ino), int64(s.Blocks), fi.Size(), true
}
