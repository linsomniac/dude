//go:build linux

package linux

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// makeDirent synthesizes a single linux_dirent64-shape record into buf
// at offset, returning the d_reclen written. Used by parser-edge tests
// to feed hand-crafted (potentially malformed) buffers through
// parseDirents.
func makeDirent(buf []byte, offset int, ino uint64, dtype uint8, name string) int {
	// reclen = 19 (prefix) + len(name) + 1 (null terminator), rounded up
	// to the next multiple of 8.
	raw := direntPrefixSize + len(name) + 1
	reclen := (raw + 7) &^ 7
	if offset+reclen > len(buf) {
		panic("makeDirent: buffer too small")
	}
	binary.NativeEndian.PutUint64(buf[offset:offset+8], ino)
	binary.NativeEndian.PutUint64(buf[offset+8:offset+16], 0) // d_off — unused
	binary.NativeEndian.PutUint16(buf[offset+16:offset+18], uint16(reclen))
	buf[offset+18] = dtype
	copy(buf[offset+19:], name)
	// Zero-fill the padding (kernel does this).
	for i := offset + 19 + len(name); i < offset+reclen; i++ {
		buf[i] = 0
	}
	return reclen
}

// TestParseDirentsEmpty: n=0 yields nothing.
func TestParseDirentsEmpty(t *testing.T) {
	buf := make([]byte, 1024)
	count, err := parseDirents(buf, 0, func(d dirent) bool { t.Fatalf("yield called: %+v", d); return false })
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if count != 0 {
		t.Fatalf("count = %d; want 0", count)
	}
}

// TestParseDirentsSingleEntry: one valid dirent yields once.
func TestParseDirentsSingleEntry(t *testing.T) {
	buf := make([]byte, 1024)
	n := makeDirent(buf, 0, 42, unix.DT_REG, "hello.txt")

	var got []dirent
	count, err := parseDirents(buf, n, func(d dirent) bool {
		// Materialize Name before next iteration would overwrite (we don't
		// have a next iteration here, but the contract is to copy).
		got = append(got, dirent{Ino: d.Ino, Type: d.Type, Name: append([]byte(nil), d.Name...)})
		return true
	})
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if count != 1 || len(got) != 1 {
		t.Fatalf("count=%d, got=%v", count, got)
	}
	if got[0].Ino != 42 || got[0].Type != unix.DT_REG || string(got[0].Name) != "hello.txt" {
		t.Fatalf("got = %+v", got[0])
	}
}

// TestParseDirentsMultipleMixedTypes: dirents with different d_type
// values are all yielded.
func TestParseDirentsMultipleMixedTypes(t *testing.T) {
	buf := make([]byte, 4096)
	offset := 0
	offset += makeDirent(buf, offset, 1, unix.DT_REG, "f")
	offset += makeDirent(buf, offset, 2, unix.DT_DIR, "d")
	offset += makeDirent(buf, offset, 3, unix.DT_LNK, "l")
	offset += makeDirent(buf, offset, 4, unix.DT_FIFO, "p")

	var got []dirent
	count, err := parseDirents(buf, offset, func(d dirent) bool {
		got = append(got, dirent{Ino: d.Ino, Type: d.Type, Name: append([]byte(nil), d.Name...)})
		return true
	})
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if count != 4 || len(got) != 4 {
		t.Fatalf("count=%d, got=%v", count, got)
	}
	wantTypes := []uint8{unix.DT_REG, unix.DT_DIR, unix.DT_LNK, unix.DT_FIFO}
	for i, w := range wantTypes {
		if got[i].Type != w {
			t.Errorf("got[%d].Type = %d; want %d", i, got[i].Type, w)
		}
	}
}

// TestParseDirentsFiltersDotAndDotDot: "." and ".." emitted by the
// kernel are filtered by the parser.
func TestParseDirentsFiltersDotAndDotDot(t *testing.T) {
	buf := make([]byte, 4096)
	offset := 0
	offset += makeDirent(buf, offset, 1, unix.DT_DIR, ".")
	offset += makeDirent(buf, offset, 2, unix.DT_DIR, "..")
	offset += makeDirent(buf, offset, 3, unix.DT_REG, "keep")

	var got []dirent
	count, err := parseDirents(buf, offset, func(d dirent) bool {
		got = append(got, dirent{Ino: d.Ino, Type: d.Type, Name: append([]byte(nil), d.Name...)})
		return true
	})
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if count != 1 || len(got) != 1 {
		t.Fatalf("count=%d, got=%v", count, got)
	}
	if string(got[0].Name) != "keep" {
		t.Fatalf("got[0] = %+v", got[0])
	}
}

// TestParseDirentsZeroReclen: a record with d_reclen = 0 returns an
// error (would loop forever).
func TestParseDirentsZeroReclen(t *testing.T) {
	buf := make([]byte, 64)
	// Write a bogus record with reclen = 0.
	binary.NativeEndian.PutUint64(buf[0:8], 1)   // ino
	binary.NativeEndian.PutUint64(buf[8:16], 0)  // off
	binary.NativeEndian.PutUint16(buf[16:18], 0) // reclen
	buf[18] = unix.DT_REG

	_, err := parseDirents(buf, 32, func(d dirent) bool { return true })
	if err == nil || !strings.Contains(err.Error(), "zero d_reclen") {
		t.Fatalf("err = %v; want zero d_reclen error", err)
	}
}

// TestParseDirentsRecLenTooSmall: d_reclen < direntPrefixSize is
// rejected.
func TestParseDirentsRecLenTooSmall(t *testing.T) {
	buf := make([]byte, 64)
	binary.NativeEndian.PutUint64(buf[0:8], 1)
	binary.NativeEndian.PutUint16(buf[16:18], 16) // too small (need >=19)
	buf[18] = unix.DT_REG

	_, err := parseDirents(buf, 32, func(d dirent) bool { return true })
	if err == nil || !strings.Contains(err.Error(), "smaller than fixed prefix") {
		t.Fatalf("err = %v; want smaller-than-fixed-prefix error", err)
	}
}

// TestParseDirentsRecLenNotAligned: d_reclen % 8 != 0 is rejected.
func TestParseDirentsRecLenNotAligned(t *testing.T) {
	buf := make([]byte, 64)
	binary.NativeEndian.PutUint64(buf[0:8], 1)
	binary.NativeEndian.PutUint16(buf[16:18], 21) // misaligned (not multiple of 8)
	buf[18] = unix.DT_REG
	copy(buf[19:], "ab\x00")

	_, err := parseDirents(buf, 32, func(d dirent) bool { return true })
	if err == nil || !strings.Contains(err.Error(), "not 8-byte aligned") {
		t.Fatalf("err = %v; want 8-byte alignment error", err)
	}
}

// TestParseDirentsRecLenPastBuffer: d_reclen that extends past `n` is
// rejected.
func TestParseDirentsRecLenPastBuffer(t *testing.T) {
	buf := make([]byte, 64)
	binary.NativeEndian.PutUint64(buf[0:8], 1)
	binary.NativeEndian.PutUint16(buf[16:18], 1024) // extends past 64-byte n
	buf[18] = unix.DT_REG

	_, err := parseDirents(buf, 32, func(d dirent) bool { return true })
	if err == nil || !strings.Contains(err.Error(), "extend past buffer") {
		t.Fatalf("err = %v; want extend-past-buffer error", err)
	}
}

// TestParseDirentsLongName: 255-character NAME_MAX names parse intact.
func TestParseDirentsLongName(t *testing.T) {
	buf := make([]byte, 4096)
	longName := strings.Repeat("a", 255)
	n := makeDirent(buf, 0, 1, unix.DT_REG, longName)

	var got dirent
	_, err := parseDirents(buf, n, func(d dirent) bool {
		got = dirent{Ino: d.Ino, Type: d.Type, Name: append([]byte(nil), d.Name...)}
		return true
	})
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if string(got.Name) != longName {
		t.Fatalf("got len=%d; want 255", len(got.Name))
	}
}

// TestParseDirentsEarlyStop: yield returning false halts parsing and
// returns io.EOF.
func TestParseDirentsEarlyStop(t *testing.T) {
	buf := make([]byte, 4096)
	offset := 0
	offset += makeDirent(buf, offset, 1, unix.DT_REG, "a")
	offset += makeDirent(buf, offset, 2, unix.DT_REG, "b")
	offset += makeDirent(buf, offset, 3, unix.DT_REG, "c")

	var calls int
	count, err := parseDirents(buf, offset, func(d dirent) bool {
		calls++
		return calls < 2 // stop after first
	})
	if !errors.Is(err, io.EOF) {
		t.Fatalf("err = %v; want io.EOF", err)
	}
	if count != 1 {
		t.Fatalf("count = %d; want 1", count)
	}
	if calls != 2 {
		t.Fatalf("calls = %d; want 2 (last call returned false)", calls)
	}
}

// TestParseDirentsBufferOverflow: n > len(buf) is rejected.
func TestParseDirentsBufferOverflow(t *testing.T) {
	buf := make([]byte, 64)
	_, err := parseDirents(buf, 128, func(d dirent) bool { return true })
	if err == nil || !strings.Contains(err.Error(), "more bytes than buffer holds") {
		t.Fatalf("err = %v; want buffer-overflow error", err)
	}
}

// TestReadDirentsLiveDir: integration test against an actual directory.
// Verifies the syscall wiring produces real records that parseDirents
// can consume.
func TestReadDirentsLiveDir(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a", "b", "c"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}

	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer unix.Close(fd)

	buf := make([]byte, getdentsBufSize)
	n, err := readDirents(context.Background(), fd, buf)
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("readDirents: %v", err)
	}
	if n == 0 {
		t.Fatal("readDirents returned n=0 for non-empty dir")
	}

	var names []string
	if _, perr := parseDirents(buf, n, func(d dirent) bool {
		names = append(names, string(d.Name))
		return true
	}); perr != nil {
		t.Fatalf("parseDirents: %v", perr)
	}
	if len(names) != 3 {
		t.Fatalf("got %d names; want 3 (%v)", len(names), names)
	}
}
