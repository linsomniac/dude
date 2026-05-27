//go:build linux

package testfix

import (
	"os"
	"syscall"
	"testing"
)

// StatBits returns (Dev, Ino, st_blocks-raw-sectors, st_size) from the
// platform's syscall.Stat_t. Linux uses uint64 for Dev/Ino/Blocks; Darwin
// would need a separate variant — Phase 1 testfix tests are Linux-only.
func StatBits(t *testing.T, path string) (uint64, uint64, int64, int64) {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat %s: %v", path, err)
	}
	s, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("non-syscall.Stat_t on %s", path)
	}
	return uint64(s.Dev), s.Ino, int64(s.Blocks), fi.Size()
}
