//go:build !unix

package stdlib

import "io/fs"

// statInfo stub for non-unix platforms (Windows). Returns ok=false; Phase 1
// is not functional on Windows, but the code compiles.
func statInfo(fi fs.FileInfo) (dev, ino uint64, nlink uint32, blocks int64, ok bool) {
	_ = fi
	return 0, 0, 0, 0, false
}
