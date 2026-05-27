//go:build linux

package linux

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
	if statxMask != wantMask {
		t.Fatalf("statxMask = %#x; want %#x", statxMask, wantMask)
	}
	wantRequired := uint32(unix.STATX_TYPE | unix.STATX_MODE | unix.STATX_INO | unix.STATX_SIZE | unix.STATX_BLOCKS)
	if requiredStatxFields != wantRequired {
		t.Fatalf("requiredStatxFields = %#x; want %#x", requiredStatxFields, wantRequired)
	}
}

// TestStatxFlagShape locks the flag pair. AT_STATX_SYNC_AS_STAT applies
// to both; AT_SYMLINK_NOFOLLOW only to the no-follow variant.
func TestStatxFlagShape(t *testing.T) {
	if statxFlagsNoFollow != unix.AT_STATX_SYNC_AS_STAT|unix.AT_SYMLINK_NOFOLLOW {
		t.Errorf("statxFlagsNoFollow wrong: %#x", statxFlagsNoFollow)
	}
	if statxFlagsFollow != unix.AT_STATX_SYNC_AS_STAT {
		t.Errorf("statxFlagsFollow wrong: %#x", statxFlagsFollow)
	}
}

// TestValidateStatxMaskComplete: mask containing every required bit
// returns nil.
func TestValidateStatxMaskComplete(t *testing.T) {
	sx := &unix.Statx_t{Mask: requiredStatxFields}
	if err := validateStatxMask(sx); err != nil {
		t.Fatalf("err = %v; want nil", err)
	}
}

// TestValidateStatxMaskMissing: each individual missing required bit
// triggers errStatxIncomplete.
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
			sx := &unix.Statx_t{Mask: requiredStatxFields &^ tc.drop}
			if err := validateStatxMask(sx); !errors.Is(err, errStatxIncomplete) {
				t.Fatalf("missing %s: err = %v; want errStatxIncomplete", tc.name, err)
			}
		})
	}
}

// TestValidateStatxMaskNlinkNotRequired: NLINK is in statxMask but NOT
// in requiredStatxFields; dropping it is OK.
func TestValidateStatxMaskNlinkNotRequired(t *testing.T) {
	sx := &unix.Statx_t{Mask: requiredStatxFields} // NLINK already not in required
	if err := validateStatxMask(sx); err != nil {
		t.Fatalf("missing NLINK should be OK: %v", err)
	}
}

// TestStatxModeIFMT runs statxMode against each S_IFMT kind and
// asserts the recovered fs.FileMode bits match what os.Lstat would
// return for the same kind. Uses real fixture files under t.TempDir
// (regular file + dir + symlink) and synthesizes the unusual kinds
// (FIFO via mkfifo, others left as synthetic Statx_t).
func TestStatxModeIFMT(t *testing.T) {
	dir := t.TempDir()

	// Regular file.
	regPath := filepath.Join(dir, "reg")
	if err := os.WriteFile(regPath, []byte("hi"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	// Subdir.
	subPath := filepath.Join(dir, "sub")
	if err := os.Mkdir(subPath, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	// Symlink.
	linkPath := filepath.Join(dir, "link")
	if err := os.Symlink("reg", linkPath); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	// FIFO (named pipe).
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
			if err := statAt(dirFD, tc.name, false, &sx); err != nil {
				t.Fatalf("statAt: %v", err)
			}
			gotMode := statxMode(&sx)
			gotType := gotMode &^ fs.ModePerm
			if gotType != tc.wantBit {
				t.Errorf("%s: gotType=%v wantBit=%v (full mode=%v)", tc.name, gotType, tc.wantBit, gotMode)
			}
			// Cross-check against os.Lstat for the same entry: the
			// resulting fs.FileMode TYPE bits must match.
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
	if err := statAt(dirFD, "f", false, &sx); err != nil {
		t.Fatalf("statAt: %v", err)
	}
	dev, ino, nlink, blocks, ok := statInfo(&sx)
	if !ok {
		t.Fatalf("statInfo returned ok=false")
	}
	if dev == 0 || ino == 0 {
		t.Fatalf("statInfo: dev=%d ino=%d (want nonzero)", dev, ino)
	}
	_ = nlink
	if blocks <= 0 {
		t.Fatalf("blocks = %d; want > 0 for a written file", blocks)
	}
	if int64(sx.Size) != int64(len("hello world")) {
		t.Fatalf("size = %d; want %d", sx.Size, len("hello world"))
	}

	// Cross-check against syscall.Lstat (the same syscall that backs
	// os.Lstat); statx must give the same numbers.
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

	// No-follow: link is reported as a symlink.
	var noFollow unix.Statx_t
	if err := statAt(dirFD, "link", false, &noFollow); err != nil {
		t.Fatalf("statAt no-follow: %v", err)
	}
	if uint32(noFollow.Mode)&syscall.S_IFMT != syscall.S_IFLNK {
		t.Errorf("no-follow: mode=%#o; want S_IFLNK", noFollow.Mode)
	}

	// Follow: link returns target (regular file).
	var follow unix.Statx_t
	if err := statAt(dirFD, "link", true, &follow); err != nil {
		t.Fatalf("statAt follow: %v", err)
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
	err = statAt(dirFD, "no-such-entry", false, &sx)
	if !errors.Is(err, unix.ENOENT) {
		t.Fatalf("err = %v; want ENOENT", err)
	}
}
