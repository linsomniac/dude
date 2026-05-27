//go:build unix

package stdlib

import (
	"io/fs"
	"syscall"
)

// statInfo extracts dev/ino/nlink/blocks from an fs.FileInfo on unix
// platforms. On non-unix platforms (Windows), the stub in stat_other.go
// returns ok=false and all-zero values — Phase 1 is not functional on
// Windows, but the code compiles.
func statInfo(fi fs.FileInfo) (dev, ino uint64, nlink uint32, blocks int64, ok bool) {
	s, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, 0, 0, false
	}
	return uint64(s.Dev), uint64(s.Ino), uint32(s.Nlink), int64(s.Blocks), true
}
