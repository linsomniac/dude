//go:build linux

package linux

import (
	"errors"
	"io/fs"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// statxMask is the field union the reducer actually consumes (SPEC § 3.1
// table; PHASE_4.md § 4.4). It equals STATX_BASIC_STATS | STATX_BLOCKS
// minus times/ownership we don't read:
//
//	STATX_TYPE   — file type bits in stx_mode (regular/dir/lnk/fifo/sock/chr/blk)
//	STATX_MODE   — full mode bits (used by classifyKind via the Mode field)
//	STATX_NLINK  — st_nlink (informational; not used to gate dedup per SPEC § 3.2)
//	STATX_INO    — st_ino (dedup key)
//	STATX_SIZE   — st_size (apparent-mode bytes)
//	STATX_BLOCKS — st_blocks (disk-mode bytes)
//
// stx_dev_{major,minor} are always populated regardless of mask (kernel
// behavior; the mask is for "optional" fields). We use stx_dev_major /
// stx_dev_minor as the (dev) component of the dedup key via unix.Mkdev.
const statxMask uint32 = unix.STATX_TYPE | unix.STATX_MODE | unix.STATX_NLINK | unix.STATX_INO | unix.STATX_SIZE | unix.STATX_BLOCKS

// statxFlagsNoFollow / statxFlagsFollow are the per-call flag arguments
// for unix.Statx. AT_STATX_SYNC_AS_STAT matches stat(2) sync semantics
// (the default, but we set it explicitly to be insensitive to kernel
// default changes).
const (
	statxFlagsNoFollow = unix.AT_STATX_SYNC_AS_STAT | unix.AT_SYMLINK_NOFOLLOW
	statxFlagsFollow   = unix.AT_STATX_SYNC_AS_STAT
)

// errStatxIncomplete is returned by statAt when the kernel ignored part
// of our requested field mask (e.g. unusual filesystem; statx(2) says
// the kernel may clear bits in stx_mask even on success). Callers map
// this to runningErrs.Other and skip the entry — better than silently
// trusting zero-valued fields for accounting.
var errStatxIncomplete = errors.New("statx returned without all required fields")

// requiredStatxFields is the subset of statxMask the rest of the walker
// unconditionally reads (Type + Mode + Ino + Size + Blocks). NLINK is
// requested for completeness with stdlib's Stat_t.Nlink, but the reducer
// never gates dedup on it (SPEC § 3.2 "We track every accounted leaf
// inode, not just nlink > 1"), so a missing NLINK bit downgrades to
// zero rather than rejecting the entry.
const requiredStatxFields = unix.STATX_TYPE | unix.STATX_MODE | unix.STATX_INO | unix.STATX_SIZE | unix.STATX_BLOCKS

// statAt invokes unix.Statx at `dirfd` for `name` (relative to dirfd) and
// fills the provided unix.Statx_t. The buffer is caller-owned (reusable)
// so we don't allocate per call.
//
// Returns the same errors unix.Statx returns; the caller maps EACCES /
// EPERM / ENOENT / etc. via classifyMetadataErr. Additionally returns
// errStatxIncomplete when the kernel cleared any of the bits we depend
// on (see requiredStatxFields).
//
// Test seam: processDirent calls statAtFn (defaults to statAt). Tests
// can override to simulate ENOENT races, EACCES targets, or unusual
// kernels.
func statAt(dirfd int, name string, follow bool, out *unix.Statx_t) error {
	flags := statxFlagsNoFollow
	if follow {
		flags = statxFlagsFollow
	}
	// EINTR retry: stdlib's os.Lstat/os.Stat retry EINTR transparently
	// via runtime/internal/syscall; raw unix.Statx does not. Stay in
	// lockstep with stdlib so a signal mid-walk doesn't turn an entry
	// into a spurious Other counted in the footer.
	for {
		err := unix.Statx(dirfd, name, flags, int(statxMask), out)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		return validateStatxMask(out)
	}
}

// validateStatxMask returns errStatxIncomplete if any field in
// requiredStatxFields was cleared by the kernel. Split out from statAt
// so a unit test can drive it directly with a hand-built unix.Statx_t.
func validateStatxMask(out *unix.Statx_t) error {
	if out.Mask&requiredStatxFields != requiredStatxFields {
		return errStatxIncomplete
	}
	return nil
}

// statAtFn is the function the walker actually calls. Production uses
// statAt; tests can override (see walker_edge_test.go's ENOENT-race
// injection). Package-private — production code outside this package
// cannot reach it.
var statAtFn = statAt

// statxFileInfo wraps a unix.Statx_t in a minimal fs.FileInfo so we can
// pass it into classifyKind / entryBytes without duplicating the kind /
// accounting logic per walker. Only the methods classifyKind / entryBytes
// actually call are implemented; the rest panic to catch contract drift.
//
// AIDEV-NOTE: The stdlib walker calls classifyKind / entryBytes on
// fs.FileInfo. Rather than duplicate that logic in the linux walker
// (it's pure-function), we adapt unix.Statx_t to fs.FileInfo at the
// call site. The adapter is small and keeps the kind / accounting logic
// single-sourced in spirit. ModTime panics because statxMask doesn't
// request times; a caller adding a times-using path must extend
// statxMask too.
type statxFileInfo struct {
	sx   *unix.Statx_t
	name string
}

func (s statxFileInfo) Name() string       { return s.name }
func (s statxFileInfo) Size() int64        { return int64(s.sx.Size) }
func (s statxFileInfo) Mode() fs.FileMode  { return statxMode(s.sx) }
func (s statxFileInfo) ModTime() time.Time { panic("statxFileInfo: ModTime not in statxMask") }
func (s statxFileInfo) IsDir() bool        { return s.sx.Mode&syscall.S_IFMT == syscall.S_IFDIR }
func (s statxFileInfo) Sys() any           { return statxSys{Sx: s.sx} }

// statxSys is the value returned by FileInfo.Sys() for callers expecting
// stat-like fields. The stdlib walker's statInfo unpacks *syscall.Stat_t;
// ours unpacks statxSys (or, in practice, the *unix.Statx_t directly via
// statInfo below). Kept as a typed wrapper so a future caller that
// type-asserts fi.Sys() finds the kernel struct rather than a raw
// pointer.
type statxSys struct {
	Sx *unix.Statx_t
}

// statxMode reconstructs fs.FileMode from statx's stx_mode (POSIX type bits
// in the high nibble). Logic mirrors os/stat_linux.go's fillFileStatFromSys
// — we keep this in lockstep so classifyKind in the stdlib walker and ours
// return identical EntryKind values for the same inode.
//
// AIDEV-NOTE: unknown S_IFMT bits map to NO mode-type bit (matching
// stdlib). An earlier draft set fs.ModeIrregular in the default case;
// that diverged from os.Lstat, which leaves no type bit. The divergence
// would have made classifyKind return KindSpecial for exotic modes
// instead of KindFile — only matters on filesystems exposing
// non-standard S_IFMT values, but the conformance contract demands
// lockstep.
func statxMode(sx *unix.Statx_t) fs.FileMode {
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

// statInfo (linux-walker-internal helper, sibling to stdlib's statInfo)
// extracts the same five values the rest of the walker machinery uses
// from a unix.Statx_t. We do NOT export this to share with stdlib — the
// two implementations live in separate packages with separate
// interpretations of the metadata source.
func statInfo(sx *unix.Statx_t) (dev, ino uint64, nlink uint32, blocks int64, ok bool) {
	return unix.Mkdev(sx.Dev_major, sx.Dev_minor),
		sx.Ino,
		sx.Nlink,
		int64(sx.Blocks),
		true
}
