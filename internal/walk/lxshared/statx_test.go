//go:build linux

package lxshared

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// TestStatxMaskShape locks in the exact set of fields PHASE_4.md § 4.4
// promises. A future refactor that drops or adds fields must explicitly
// update this constant and the test together.
func TestStatxMaskShape(t *testing.T) {
	wantMask := uint32(unix.STATX_TYPE | unix.STATX_MODE | unix.STATX_NLINK | unix.STATX_INO | unix.STATX_SIZE | unix.STATX_BLOCKS)
	if StatxMask != wantMask {
		t.Fatalf("StatxMask = %#x; want %#x", StatxMask, wantMask)
	}
	wantRequired := uint32(unix.STATX_TYPE | unix.STATX_MODE | unix.STATX_INO | unix.STATX_SIZE | unix.STATX_BLOCKS)
	if RequiredStatxFields != wantRequired {
		t.Fatalf("RequiredStatxFields = %#x; want %#x", RequiredStatxFields, wantRequired)
	}
}

// TestStatxFlagShape locks the flag pair. AT_STATX_SYNC_AS_STAT applies
// to both; AT_SYMLINK_NOFOLLOW only to the no-follow variant.
func TestStatxFlagShape(t *testing.T) {
	if StatxFlagsNoFollow != unix.AT_STATX_SYNC_AS_STAT|unix.AT_SYMLINK_NOFOLLOW {
		t.Errorf("StatxFlagsNoFollow wrong: %#x", StatxFlagsNoFollow)
	}
	if StatxFlagsFollow != unix.AT_STATX_SYNC_AS_STAT {
		t.Errorf("StatxFlagsFollow wrong: %#x", StatxFlagsFollow)
	}
}

// TestValidateStatxMaskComplete: mask containing every required bit
// returns nil.
func TestValidateStatxMaskComplete(t *testing.T) {
	sx := &unix.Statx_t{Mask: RequiredStatxFields}
	if err := ValidateStatxMask(sx); err != nil {
		t.Fatalf("err = %v; want nil", err)
	}
}

// TestValidateStatxMaskMissing: each individual missing required bit
// triggers ErrStatxIncomplete.
func TestValidateStatxMaskMissing(t *testing.T) {
	cases := []struct {
		drop uint32
		name string
	}{
		{unix.STATX_TYPE, "TYPE"},
		{unix.STATX_MODE, "MODE"},
		{unix.STATX_INO, "INO"},
		{unix.STATX_SIZE, "SIZE"},
		{unix.STATX_BLOCKS, "BLOCKS"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sx := &unix.Statx_t{Mask: RequiredStatxFields &^ tc.drop}
			if err := ValidateStatxMask(sx); !errors.Is(err, ErrStatxIncomplete) {
				t.Fatalf("missing %s: err = %v; want ErrStatxIncomplete", tc.name, err)
			}
		})
	}
}

// TestValidateStatxMaskNlinkNotRequired: NLINK is in StatxMask but NOT
// in RequiredStatxFields; dropping it is OK.
func TestValidateStatxMaskNlinkNotRequired(t *testing.T) {
	sx := &unix.Statx_t{Mask: RequiredStatxFields}
	if err := ValidateStatxMask(sx); err != nil {
		t.Fatalf("missing NLINK should be OK: %v", err)
	}
}

// TestStatxModeIFMT runs StatxMode against each S_IFMT kind and
// asserts the recovered fs.FileMode bits match what os.Lstat would
// return for the same kind.
func TestStatxModeIFMT(t *testing.T) {
	dir := t.TempDir()

	regPath := filepath.Join(dir, "reg")
	if err := os.WriteFile(regPath, []byte("hi"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	subPath := filepath.Join(dir, "sub")
	if err := os.Mkdir(subPath, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	linkPath := filepath.Join(dir, "link")
	if err := os.Symlink("reg", linkPath); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	fifoPath := filepath.Join(dir, "fifo")
	if err := unix.Mkfifo(fifoPath, 0o644); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}

	dirFD, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Open dir: %v", err)
	}
	defer unix.Close(dirFD)

	cases := []struct {
		name    string
		wantBit fs.FileMode
	}{
		{"reg", 0},
		{"sub", fs.ModeDir},
		{"link", fs.ModeSymlink},
		{"fifo", fs.ModeNamedPipe},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sx unix.Statx_t
			if err := StatAt(dirFD, tc.name, false, &sx); err != nil {
				t.Fatalf("StatAt: %v", err)
			}
			gotMode := StatxMode(&sx)
			gotType := gotMode &^ fs.ModePerm
			if gotType != tc.wantBit {
				t.Errorf("%s: gotType=%v wantBit=%v (full mode=%v)", tc.name, gotType, tc.wantBit, gotMode)
			}
			fi, err := os.Lstat(filepath.Join(dir, tc.name))
			if err != nil {
				t.Fatalf("os.Lstat: %v", err)
			}
			osType := fi.Mode() &^ fs.ModePerm
			if osType != gotType {
				t.Errorf("%s: osType=%v statxType=%v (mismatch)", tc.name, osType, gotType)
			}
		})
	}
}

// TestStatAtAgreesWithLstat: for a regular file the statx accounting
// fields (size, blocks, dev, ino) match what os.Lstat would report.
func TestStatAtAgreesWithLstat(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f")
	if err := os.WriteFile(path, []byte("hello world"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	dirFD, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer unix.Close(dirFD)

	var sx unix.Statx_t
	if err := StatAt(dirFD, "f", false, &sx); err != nil {
		t.Fatalf("StatAt: %v", err)
	}
	dev, ino, nlink, blocks, ok := StatInfo(&sx)
	if !ok {
		t.Fatalf("StatInfo returned ok=false")
	}
	if dev == 0 || ino == 0 {
		t.Fatalf("StatInfo: dev=%d ino=%d (want nonzero)", dev, ino)
	}
	_ = nlink
	if blocks <= 0 {
		t.Fatalf("blocks = %d; want > 0 for a written file", blocks)
	}
	if int64(sx.Size) != int64(len("hello world")) {
		t.Fatalf("size = %d; want %d", sx.Size, len("hello world"))
	}

	var st syscall.Stat_t
	if err := syscall.Lstat(path, &st); err != nil {
		t.Fatalf("syscall.Lstat: %v", err)
	}
	if uint64(st.Dev) != dev || uint64(st.Ino) != ino {
		t.Errorf("(dev,ino) mismatch: statx=(%d,%d) lstat=(%d,%d)", dev, ino, st.Dev, st.Ino)
	}
	if int64(st.Blocks) != blocks {
		t.Errorf("blocks mismatch: statx=%d lstat=%d", blocks, st.Blocks)
	}
}

// TestStatAtFollowVsNoFollow: a symlink reports symlink kind under
// no-follow and target kind under follow.
func TestStatAtFollowVsNoFollow(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink("target", link); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	dirFD, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer unix.Close(dirFD)

	var noFollow unix.Statx_t
	if err := StatAt(dirFD, "link", false, &noFollow); err != nil {
		t.Fatalf("StatAt no-follow: %v", err)
	}
	if uint32(noFollow.Mode)&syscall.S_IFMT != syscall.S_IFLNK {
		t.Errorf("no-follow: mode=%#o; want S_IFLNK", noFollow.Mode)
	}

	var follow unix.Statx_t
	if err := StatAt(dirFD, "link", true, &follow); err != nil {
		t.Fatalf("StatAt follow: %v", err)
	}
	if uint32(follow.Mode)&syscall.S_IFMT != syscall.S_IFREG {
		t.Errorf("follow: mode=%#o; want S_IFREG", follow.Mode)
	}
}

// TestStatAtENOENT: statx of a nonexistent name returns ENOENT.
func TestStatAtENOENT(t *testing.T) {
	dir := t.TempDir()
	dirFD, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer unix.Close(dirFD)

	var sx unix.Statx_t
	err = StatAt(dirFD, "no-such-entry", false, &sx)
	if !errors.Is(err, unix.ENOENT) {
		t.Fatalf("err = %v; want ENOENT", err)
	}
}
