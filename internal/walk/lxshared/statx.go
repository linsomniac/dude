//go:build linux

package lxshared

import (
	"errors"
	"io/fs"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// StatxMask is the field union the reducer actually consumes (SPEC § 3.1
// table; PHASE_4.md § 4.4). It equals STATX_BASIC_STATS | STATX_BLOCKS
// minus times/ownership we don't read:
//
//	STATX_TYPE   — file type bits in stx_mode (regular/dir/lnk/fifo/sock/chr/blk)
//	STATX_MODE   — full mode bits (used by ClassifyKind via the Mode field)
//	STATX_NLINK  — st_nlink (informational; not used to gate dedup per SPEC § 3.2)
//	STATX_INO    — st_ino (dedup key)
//	STATX_SIZE   — st_size (apparent-mode bytes)
//	STATX_BLOCKS — st_blocks (disk-mode bytes)
//
// stx_dev_{major,minor} are always populated regardless of mask (kernel
// behavior; the mask is for "optional" fields). We use stx_dev_major /
// stx_dev_minor as the (dev) component of the dedup key via unix.Mkdev.
const StatxMask uint32 = unix.STATX_TYPE | unix.STATX_MODE | unix.STATX_NLINK | unix.STATX_INO | unix.STATX_SIZE | unix.STATX_BLOCKS

// StatxFlagsNoFollow / StatxFlagsFollow are the per-call flag arguments
// for unix.Statx. AT_STATX_SYNC_AS_STAT matches stat(2) sync semantics
// (the default, but we set it explicitly to be insensitive to kernel
// default changes).
const (
	StatxFlagsNoFollow = unix.AT_STATX_SYNC_AS_STAT | unix.AT_SYMLINK_NOFOLLOW
	StatxFlagsFollow   = unix.AT_STATX_SYNC_AS_STAT
)

// ErrStatxIncomplete is returned by StatAt / ValidateStatxMask when the
// kernel ignored part of our requested field mask (e.g. unusual
// filesystem; statx(2) says the kernel may clear bits in stx_mask even
// on success). Callers map this to runningErrs.Other and skip the entry
// — better than silently trusting zero-valued fields for accounting.
var ErrStatxIncomplete = errors.New("statx returned without all required fields")

// RequiredStatxFields is the subset of StatxMask the rest of the walker
// unconditionally reads (Type + Mode + Ino + Size + Blocks). NLINK is
// requested for completeness with stdlib's Stat_t.Nlink, but the
// reducer never gates dedup on it (SPEC § 3.2 "We track every accounted
// leaf inode, not just nlink > 1"), so a missing NLINK bit downgrades
// to zero rather than rejecting the entry.
const RequiredStatxFields = unix.STATX_TYPE | unix.STATX_MODE | unix.STATX_INO | unix.STATX_SIZE | unix.STATX_BLOCKS

// StatAt invokes unix.Statx at `dirfd` for `name` (relative to dirfd)
// and fills the provided unix.Statx_t. The buffer is caller-owned
// (reusable) so we don't allocate per call.
//
// Returns the same errors unix.Statx returns; the caller maps EACCES /
// EPERM / ENOENT / etc. via classifyMetadataErr. Additionally returns
// ErrStatxIncomplete when the kernel cleared any of the bits we depend
// on (see RequiredStatxFields).
//
// Test seam: linux walker's processDirent calls StatAtFn (defaults to
// StatAt). Tests can override to simulate ENOENT races, EACCES targets,
// or unusual kernels.
func StatAt(dirfd int, name string, follow bool, out *unix.Statx_t) error {
	flags := StatxFlagsNoFollow
	if follow {
		flags = StatxFlagsFollow
	}
	// EINTR retry: stdlib's os.Lstat/os.Stat retry EINTR transparently
	// via runtime/internal/syscall; raw unix.Statx does not. Stay in
	// lockstep with stdlib so a signal mid-walk doesn't turn an entry
	// into a spurious Other counted in the footer.
	for {
		err := unix.Statx(dirfd, name, flags, int(StatxMask), out)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		return ValidateStatxMask(out)
	}
}

// ValidateStatxMask returns ErrStatxIncomplete if any field in
// RequiredStatxFields was cleared by the kernel. Split out from StatAt
// so the uring walker (Phase 5) can call it per CQE, and so a unit
// test can drive it directly with a hand-built unix.Statx_t.
func ValidateStatxMask(out *unix.Statx_t) error {
	if out.Mask&RequiredStatxFields != RequiredStatxFields {
		return ErrStatxIncomplete
	}
	return nil
}

// (Test seams are NOT exposed here. Each walker package owns its own
// statAtFn variable bound to lxshared.StatAt, so test injections in
// one walker can't leak into the other. See linux/seams.go for the
// linux walker's seams.)

// StatxFileInfo wraps a unix.Statx_t in a minimal fs.FileInfo so we
// can pass it into ClassifyKind / entryBytes without duplicating the
// kind / accounting logic per walker. Only the methods ClassifyKind /
// entryBytes actually call are implemented; the rest panic to catch
// contract drift.
//
// AIDEV-NOTE: The stdlib walker calls its own classifyKind / entryBytes
// on fs.FileInfo. The linux + uring walkers adapt unix.Statx_t to
// fs.FileInfo at the call site and use lxshared's ClassifyKind /
// EntryBytes. ModTime panics because StatxMask doesn't request times;
// a caller adding a times-using path must extend StatxMask too.
type StatxFileInfo struct {
	Sx      *unix.Statx_t
	NameStr string
}

func (s StatxFileInfo) Name() string       { return s.NameStr }
func (s StatxFileInfo) Size() int64        { return int64(s.Sx.Size) }
func (s StatxFileInfo) Mode() fs.FileMode  { return StatxMode(s.Sx) }
func (s StatxFileInfo) ModTime() time.Time { panic("StatxFileInfo: ModTime not in StatxMask") }
func (s StatxFileInfo) IsDir() bool        { return s.Sx.Mode&syscall.S_IFMT == syscall.S_IFDIR }
func (s StatxFileInfo) Sys() any           { return StatxSys{Sx: s.Sx} }

// StatxSys is the value returned by FileInfo.Sys() for callers
// expecting stat-like fields. The stdlib walker's statInfo unpacks
// *syscall.Stat_t; ours unpacks StatxSys (or, in practice, the
// *unix.Statx_t directly via StatInfo below). Kept as a typed wrapper
// so a future caller that type-asserts fi.Sys() finds the kernel
// struct rather than a raw pointer.
type StatxSys struct {
	Sx *unix.Statx_t
}

// StatxMode reconstructs fs.FileMode from statx's stx_mode (POSIX type
// bits in the high nibble). Logic mirrors os/stat_linux.go's
// fillFileStatFromSys — we keep this in lockstep so ClassifyKind in
// the stdlib walker and ours return identical EntryKind values for the
// same inode.
//
// AIDEV-NOTE: unknown S_IFMT bits map to NO mode-type bit (matching
// stdlib). An earlier draft set fs.ModeIrregular in the default case;
// that diverged from os.Lstat, which leaves no type bit. The divergence
// would have made ClassifyKind return KindSpecial for exotic modes
// instead of KindFile — only matters on filesystems exposing
// non-standard S_IFMT values, but the conformance contract demands
// lockstep.
func StatxMode(sx *unix.Statx_t) fs.FileMode {
	m := fs.FileMode(sx.Mode) & 0o777
	switch uint32(sx.Mode) & syscall.S_IFMT {
	case syscall.S_IFBLK:
		m |= fs.ModeDevice
	case syscall.S_IFCHR:
		m |= fs.ModeDevice | fs.ModeCharDevice
	case syscall.S_IFDIR:
		m |= fs.ModeDir
	case syscall.S_IFIFO:
		m |= fs.ModeNamedPipe
	case syscall.S_IFLNK:
		m |= fs.ModeSymlink
	case syscall.S_IFSOCK:
		m |= fs.ModeSocket
	case syscall.S_IFREG:
		// regular file — no mode bit beyond perms
	}
	if sx.Mode&syscall.S_ISUID != 0 {
		m |= fs.ModeSetuid
	}
	if sx.Mode&syscall.S_ISGID != 0 {
		m |= fs.ModeSetgid
	}
	if sx.Mode&syscall.S_ISVTX != 0 {
		m |= fs.ModeSticky
	}
	return m
}

// StatInfo extracts the same five values the rest of the walker
// machinery uses from a unix.Statx_t.
func StatInfo(sx *unix.Statx_t) (dev, ino uint64, nlink uint32, blocks int64, ok bool) {
	return unix.Mkdev(sx.Dev_major, sx.Dev_minor),
		sx.Ino,
		sx.Nlink,
		int64(sx.Blocks),
		true
}
