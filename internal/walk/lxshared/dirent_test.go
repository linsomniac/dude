//go:build linux

package lxshared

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
// ParseDirents.
func makeDirent(buf []byte, offset int, ino uint64, dtype uint8, name string) int {
	// reclen = 19 (prefix) + len(name) + 1 (null terminator), rounded up
	// to the next multiple of 8.
	raw := DirentPrefixSize + len(name) + 1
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
	count, bc, err := ParseDirents(buf, 0, func(d Dirent) bool { t.Fatalf("yield called: %+v", d); return false })
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if count != 0 {
		t.Fatalf("count = %d; want 0", count)
	}
	if bc != 0 {
		t.Fatalf("bc = %d; want 0", bc)
	}
}

// TestParseDirentsSingleEntry: one valid dirent yields once.
func TestParseDirentsSingleEntry(t *testing.T) {
	buf := make([]byte, 1024)
	n := makeDirent(buf, 0, 42, unix.DT_REG, "hello.txt")

	var got []Dirent
	count, bc, err := ParseDirents(buf, n, func(d Dirent) bool {
		got = append(got, Dirent{Ino: d.Ino, Type: d.Type, Name: append([]byte(nil), d.Name...)})
		return true
	})
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if count != 1 || len(got) != 1 {
		t.Fatalf("count=%d, got=%v", count, got)
	}
	if bc != n {
		t.Fatalf("bc = %d; want %d", bc, n)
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

	var got []Dirent
	count, bc, err := ParseDirents(buf, offset, func(d Dirent) bool {
		got = append(got, Dirent{Ino: d.Ino, Type: d.Type, Name: append([]byte(nil), d.Name...)})
		return true
	})
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if count != 4 || len(got) != 4 {
		t.Fatalf("count=%d, got=%v", count, got)
	}
	if bc != offset {
		t.Fatalf("bc = %d; want %d", bc, offset)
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

	var got []Dirent
	count, _, err := ParseDirents(buf, offset, func(d Dirent) bool {
		got = append(got, Dirent{Ino: d.Ino, Type: d.Type, Name: append([]byte(nil), d.Name...)})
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
	binary.NativeEndian.PutUint64(buf[0:8], 1)   // ino
	binary.NativeEndian.PutUint64(buf[8:16], 0)  // off
	binary.NativeEndian.PutUint16(buf[16:18], 0) // reclen
	buf[18] = unix.DT_REG

	_, _, err := ParseDirents(buf, 32, func(d Dirent) bool { return true })
	if err == nil || !strings.Contains(err.Error(), "zero d_reclen") {
		t.Fatalf("err = %v; want zero d_reclen error", err)
	}
}

// TestParseDirentsRecLenTooSmall: d_reclen < DirentPrefixSize is rejected.
func TestParseDirentsRecLenTooSmall(t *testing.T) {
	buf := make([]byte, 64)
	binary.NativeEndian.PutUint64(buf[0:8], 1)
	binary.NativeEndian.PutUint16(buf[16:18], 16)
	buf[18] = unix.DT_REG

	_, _, err := ParseDirents(buf, 32, func(d Dirent) bool { return true })
	if err == nil || !strings.Contains(err.Error(), "smaller than fixed prefix") {
		t.Fatalf("err = %v; want smaller-than-fixed-prefix error", err)
	}
}

// TestParseDirentsRecLenNotAligned: d_reclen % 8 != 0 is rejected.
func TestParseDirentsRecLenNotAligned(t *testing.T) {
	buf := make([]byte, 64)
	binary.NativeEndian.PutUint64(buf[0:8], 1)
	binary.NativeEndian.PutUint16(buf[16:18], 21)
	buf[18] = unix.DT_REG
	copy(buf[19:], "ab\x00")

	_, _, err := ParseDirents(buf, 32, func(d Dirent) bool { return true })
	if err == nil || !strings.Contains(err.Error(), "not 8-byte aligned") {
		t.Fatalf("err = %v; want 8-byte alignment error", err)
	}
}

// TestParseDirentsRecLenPastBuffer: d_reclen that extends past `n` is
// rejected.
func TestParseDirentsRecLenPastBuffer(t *testing.T) {
	buf := make([]byte, 64)
	binary.NativeEndian.PutUint64(buf[0:8], 1)
	binary.NativeEndian.PutUint16(buf[16:18], 1024)
	buf[18] = unix.DT_REG

	_, _, err := ParseDirents(buf, 32, func(d Dirent) bool { return true })
	if err == nil || !strings.Contains(err.Error(), "extend past buffer") {
		t.Fatalf("err = %v; want extend-past-buffer error", err)
	}
}

// TestParseDirentsLongName: 255-character NAME_MAX names parse intact.
func TestParseDirentsLongName(t *testing.T) {
	buf := make([]byte, 4096)
	longName := strings.Repeat("a", 255)
	n := makeDirent(buf, 0, 1, unix.DT_REG, longName)

	var got Dirent
	_, _, err := ParseDirents(buf, n, func(d Dirent) bool {
		got = Dirent{Ino: d.Ino, Type: d.Type, Name: append([]byte(nil), d.Name...)}
		return true
	})
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if string(got.Name) != longName {
		t.Fatalf("got len=%d; want 255", len(got.Name))
	}
}

// TestParseDirentsBufferOverflow: n > len(buf) is rejected.
func TestParseDirentsBufferOverflow(t *testing.T) {
	buf := make([]byte, 64)
	_, _, err := ParseDirents(buf, 128, func(d Dirent) bool { return true })
	if err == nil || !strings.Contains(err.Error(), "more bytes than buffer holds") {
		t.Fatalf("err = %v; want buffer-overflow error", err)
	}
}

// TestReadDirentsLiveDir: integration test against an actual directory.
// Verifies the syscall wiring produces real records that ParseDirents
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

	buf := make([]byte, GetdentsBufSize)
	n, err := ReadDirents(context.Background(), fd, buf)
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("ReadDirents: %v", err)
	}
	if n == 0 {
		t.Fatal("ReadDirents returned n=0 for non-empty dir")
	}

	var names []string
	if _, _, perr := ParseDirents(buf, n, func(d Dirent) bool {
		names = append(names, string(d.Name))
		return true
	}); perr != nil {
		t.Fatalf("ParseDirents: %v", perr)
	}
	if len(names) != 3 {
		t.Fatalf("got %d names; want 3 (%v)", len(names), names)
	}
}

// --- Phase 5 M1 new tests for batched consumption + nil-on-yield-false ---

// TestParseDirents_BatchedConsumption: fill a buf with 10 records, stop
// the yield after 4 records, resume on buf[bytesConsumed:] and yield
// the remaining 6. Validates the M1 API redesign that exposes
// bytesConsumed so the uring walker can resume parsing within one
// getdents buffer.
func TestParseDirents_BatchedConsumption(t *testing.T) {
	buf := make([]byte, 4096)
	offset := 0
	for i := 0; i < 10; i++ {
		offset += makeDirent(buf, offset, uint64(100+i), unix.DT_REG, string(rune('a'+i)))
	}

	// Round 1: stop after 4 records. The callback returns false BEFORE
	// appending when the batch is full, so the parser leaves offset at
	// the start of the next-to-be-processed record (the 5th here).
	// This is the canonical "batch-full" pattern the uring walker uses.
	var got1 []string
	count1, bc1, err := ParseDirents(buf, offset, func(d Dirent) bool {
		if len(got1) >= 4 {
			return false // batch full; redeliver on next round
		}
		got1 = append(got1, string(d.Name))
		return true
	})
	if err != nil {
		t.Fatalf("round 1 err: %v", err)
	}
	if count1 != 4 || len(got1) != 4 {
		t.Fatalf("round 1: count=%d, got=%v", count1, got1)
	}
	if bc1 <= 0 || bc1 >= offset {
		t.Fatalf("round 1: bc=%d; want 0 < bc < %d", bc1, offset)
	}
	wantR1 := []string{"a", "b", "c", "d"}
	for i, w := range wantR1 {
		if got1[i] != w {
			t.Fatalf("round 1 got[%d]=%q; want %q", i, got1[i], w)
		}
	}

	// Round 2: resume on buf[bc1:offset]; yield remaining 6.
	var got2 []string
	count2, bc2, err := ParseDirents(buf[bc1:offset], offset-bc1, func(d Dirent) bool {
		got2 = append(got2, string(d.Name))
		return true
	})
	if err != nil {
		t.Fatalf("round 2 err: %v", err)
	}
	if count2 != 6 || len(got2) != 6 {
		t.Fatalf("round 2: count=%d, got=%v", count2, got2)
	}
	if bc2 != offset-bc1 {
		t.Fatalf("round 2: bc=%d; want %d", bc2, offset-bc1)
	}
	wantR2 := []string{"e", "f", "g", "h", "i", "j"}
	for i, w := range wantR2 {
		if got2[i] != w {
			t.Fatalf("round 2 got[%d]=%q; want %q", i, got2[i], w)
		}
	}
}

// TestParseDirents_YieldFalseHasNoEOF: yield returning false returns
// nil error, NOT io.EOF. Catches a regression of the Phase 5 M1 API
// redesign that dropped the io.EOF sentinel.
func TestParseDirents_YieldFalseHasNoEOF(t *testing.T) {
	buf := make([]byte, 4096)
	offset := 0
	offset += makeDirent(buf, offset, 1, unix.DT_REG, "a")
	offset += makeDirent(buf, offset, 2, unix.DT_REG, "b")

	var calls int
	_, _, err := ParseDirents(buf, offset, func(d Dirent) bool {
		calls++
		return false // stop on first
	})
	if err != nil {
		t.Fatalf("err = %v; want nil (no io.EOF sentinel)", err)
	}
	if errors.Is(err, io.EOF) {
		t.Fatal("got io.EOF sentinel; Phase 5 M1 removed that")
	}
	if calls != 1 {
		t.Fatalf("calls = %d; want 1", calls)
	}
}

// TestParseDirents_MalformedReturnsConsumedOffset: inject a malformed
// record at position 5; assert bytesConsumed points at the start of
// the malformed record (so the caller knows how far it got before the
// error fired).
func TestParseDirents_MalformedReturnsConsumedOffset(t *testing.T) {
	buf := make([]byte, 4096)
	offset := 0
	// 5 valid records.
	for i := 0; i < 5; i++ {
		offset += makeDirent(buf, offset, uint64(100+i), unix.DT_REG, string(rune('a'+i)))
	}
	startOfMalformed := offset
	// 6th record: malformed (zero d_reclen at offset 16+).
	binary.NativeEndian.PutUint64(buf[offset:offset+8], 99)
	binary.NativeEndian.PutUint64(buf[offset+8:offset+16], 0)
	binary.NativeEndian.PutUint16(buf[offset+16:offset+18], 0) // bad
	buf[offset+18] = unix.DT_REG
	offset += 32 // total bytes including the malformed record

	var got int
	count, bc, err := ParseDirents(buf, offset, func(d Dirent) bool {
		got++
		return true
	})
	if err == nil {
		t.Fatal("err = nil; want zero d_reclen error")
	}
	if !strings.Contains(err.Error(), "zero d_reclen") {
		t.Fatalf("err = %v; want zero d_reclen", err)
	}
	if count != 5 {
		t.Fatalf("count = %d; want 5 (the records before the malformed one)", count)
	}
	if got != 5 {
		t.Fatalf("got = %d; want 5", got)
	}
	if bc != startOfMalformed {
		t.Fatalf("bc = %d; want %d (start of malformed record)", bc, startOfMalformed)
	}
}
