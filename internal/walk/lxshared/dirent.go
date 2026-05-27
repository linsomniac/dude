//go:build linux

package lxshared

import (
	"context"
	"encoding/binary"
	"errors"
	"io"

	"golang.org/x/sys/unix"
)

// GetdentsBufSize is the per-worker dirent buffer size in bytes. 64 KiB
// balances syscall overhead (larger buffers -> fewer getdents calls per
// dir) against working-set pressure (smaller buffers -> better cache
// residency). At ~280 bytes per dirent (worst case: 255-char d_name +
// the 19-byte fixed prefix, rounded to 8-byte d_reclen alignment),
// 64 KiB holds ~230 dirents — well above the 4096-entry batch flush.
// Most directories have fanout < 1000 and fit in a single getdents call.
//
// AIDEV-NOTE: The 64 KiB buffer is a local variable in workerLoop —
// allocated once per worker (workers live for one WalkRoot call). Go's
// escape analysis decides whether it ends up on the stack or heap; the
// contract here is "once-per-worker," not "on the stack."
const GetdentsBufSize = 64 << 10

// linux_dirent64 layout (man 2 getdents64):
//
//	ino_t          d_ino;     // 8 bytes
//	off_t          d_off;     // 8 bytes
//	unsigned short d_reclen;  // 2 bytes — size of THIS record incl. d_name
//	unsigned char  d_type;    // 1 byte
//	char           d_name[];  // null-terminated; padded to 8-byte d_reclen alignment
//
// d_type values (man 5 dirent):
//
//	DT_UNKNOWN=0  DT_FIFO=1  DT_CHR=2  DT_DIR=4
//	DT_BLK=6      DT_REG=8   DT_LNK=10 DT_SOCK=12 DT_WHT=14
const DirentPrefixSize = 19 // 8+8+2+1

// Dirent is the parsed view of one record from getdents64's buffer.
// Names point INTO the caller's buffer (no copy); callers that need a
// stable string must allocate (`string(Dirent.Name)`). The walker does
// this exactly once per accounted entry, at Entry construction time.
type Dirent struct {
	Ino  uint64
	Type uint8
	Name []byte // null-stripped, points into getdents buffer
}

// ParseDirents walks the buffer filled by unix.Getdents and invokes
// the accept callback for each non-"./.." record. `n` is the count
// returned by Getdents (bytes consumed by the kernel).
//
// **Accept/reject callback contract.** The callback is a PREDICATE,
// not a "process this and tell me if you want more": its return value
// is the caller's verdict on whether the parser may advance PAST this
// record.
//   - `true` ("accept") — the caller has consumed the record; the
//     parser advances past it and increments `records`.
//   - `false` ("reject") — the caller has NOT consumed the record; the
//     parser stops AT the start of this record (so a follow-up call
//     with `buf[bytesConsumed:n]` re-yields the same record).
//
// Callers MUST gate side-effects accordingly: a callback that mutates
// state and then returns `false` will cause double-processing on
// resume. The canonical batched-callers pattern is:
//
//	yield := func(d Dirent) bool {
//	    if batchFull { return false }
//	    appendToBatch(d)
//	    return true
//	}
//
// Returns:
//   - records: the number of records the callback ACCEPTED (returned
//     true for); excludes "." / ".." (filtered by the parser) and the
//     rejected record (if any).
//   - bytesConsumed: the offset into buf immediately after the last
//     accepted record (or after the last "."/".." filter). On a clean
//     end-of-buffer this equals `n`. On callback-rejection this is
//     the offset at the START of the rejected record. Callers that
//     want to resume parsing call again with `buf[bytesConsumed:n]`.
//   - err: a parser error (malformed dirent), or nil. On
//     callback-rejection, err is nil (NOT io.EOF — Phase 5 M1
//     redesign removed the EOF sentinel because "caller rejected" is
//     not an end-of-input condition).
//
// Endianness: getdents64 writes native-endian scalars (the syscall is
// kernel-internal struct copy — no on-wire conversion). Use
// binary.NativeEndian so the parser works on ppc64 / s390x alongside
// the more common amd64 / arm64.
//
// AIDEV-NOTE: Phase 5 M1 changed the signature from
// `(int, error)` returning io.EOF on yield-false to
// `(int, int, error)` returning nil on yield-false. The uring walker
// (internal/walk/uring) needs bytesConsumed to resume parsing within
// one getdents buffer across multiple 256-entry batches; the linux
// walker just discards the extra return.
func ParseDirents(buf []byte, n int, yield func(d Dirent) bool) (records, bytesConsumed int, err error) {
	if n <= 0 {
		return 0, 0, nil
	}
	if n > len(buf) {
		return 0, 0, errors.New("getdents returned more bytes than buffer holds")
	}
	offset := 0
	for offset < n {
		if n-offset < DirentPrefixSize {
			return records, offset, errors.New("dirent truncated: not enough bytes for fixed prefix")
		}
		// d_reclen is at offset 16 (after d_ino[0..8) and d_off[8..16)).
		reclen := binary.NativeEndian.Uint16(buf[offset+16 : offset+18])
		if reclen == 0 {
			return records, offset, errors.New("dirent has zero d_reclen (would loop forever)")
		}
		if int(reclen) < DirentPrefixSize {
			return records, offset, errors.New("dirent d_reclen smaller than fixed prefix")
		}
		if reclen%8 != 0 {
			// linux_dirent64 is padded to 8-byte alignment by the kernel
			// (see fs/readdir.c filldir64). A reclen that isn't a
			// multiple of 8 means the buffer is corrupt.
			return records, offset, errors.New("dirent d_reclen not 8-byte aligned")
		}
		if offset+int(reclen) > n {
			return records, offset, errors.New("dirent d_reclen would extend past buffer")
		}
		ino := binary.NativeEndian.Uint64(buf[offset : offset+8])
		dtype := buf[offset+18]
		// d_name starts at offset 19 (within the record). It is null-
		// terminated and padded to make d_reclen a multiple of 8. We
		// trim at the first null.
		nameStart := offset + 19
		nameEnd := offset + int(reclen)
		nameBytes := buf[nameStart:nameEnd]
		// Trim trailing nulls (padding) and the terminator. The kernel
		// guarantees at least one null byte; we look for the first.
		terminator := -1
		for i, b := range nameBytes {
			if b == 0 {
				terminator = i
				break
			}
		}
		if terminator < 0 {
			return records, offset, errors.New("dirent d_name has no null terminator")
		}
		nameBytes = nameBytes[:terminator]
		// Skip "." and ".." — they're emitted by the kernel and must
		// never reach the walker. This is the only filtering we do in
		// the parser.
		if isDotOrDotDot(nameBytes) {
			offset += int(reclen)
			continue
		}
		d := Dirent{Ino: ino, Type: dtype, Name: nameBytes}
		if !yield(d) {
			// Caller-requested stop. bytesConsumed reports the offset
			// at the START of this record (not after it) — the record
			// has been parsed but NOT delivered to the caller, so the
			// next ParseDirents call on buf[bytesConsumed:n] re-parses
			// it and re-yields. Phase 5 M1: no io.EOF sentinel.
			return records, offset, nil
		}
		records++
		offset += int(reclen)
	}
	return records, offset, nil
}

func isDotOrDotDot(name []byte) bool {
	switch len(name) {
	case 1:
		return name[0] == '.'
	case 2:
		return name[0] == '.' && name[1] == '.'
	default:
		return false
	}
}

// ReadDirents wraps unix.Getdents with EINTR retry. On EOF (Getdents
// returns 0), returns (0, io.EOF). Other errors propagate unchanged.
//
// The walkCtx parameter lets us bail out on cancellation BETWEEN EINTR
// retries — otherwise a SIGINT followed by another EINTR would loop us
// back into the blocking syscall instead of returning to the worker's
// context check (PHASE_4.md codex M2 finding 2).
//
// Test seam: workers call ReadDirentsFn (defaults to ReadDirents).
// Tests inject malformed buffers or specific errors by swapping
// ReadDirentsFn for one test, then restoring it (always via t.Cleanup).
func ReadDirents(walkCtx context.Context, fd int, buf []byte) (int, error) {
	for {
		n, err := unix.Getdents(fd, buf)
		if err == nil && n == 0 {
			return 0, io.EOF
		}
		if errors.Is(err, unix.EINTR) {
			if walkCtx.Err() != nil {
				return 0, walkCtx.Err()
			}
			continue
		}
		return n, err
	}
}

// (Test seams are NOT exposed here. Each walker package owns its own
// readDirentsFn / statAtFn variables bound to lxshared.ReadDirents /
// lxshared.StatAt, so test injections in one walker can't leak into
// the other. See linux/seams.go for the linux walker's seams.)
