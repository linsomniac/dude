//go:build linux

package lxshared

import (
	"context"
	"errors"
	"io/fs"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/jafo/dude/internal/model"
)

// ClassifyKind maps an fs.FileInfo to one of the four EntryKind values
// (Dir, Symlink, Special, File). Verbatim semantics from the linux +
// stdlib walkers — single-sourced here so all three walkers agree.
func ClassifyKind(fi fs.FileInfo) model.EntryKind {
	if fi.IsDir() {
		return model.KindDir
	}
	m := fi.Mode()
	if m&fs.ModeSymlink != 0 {
		return model.KindSymlink
	}
	if m&(fs.ModeNamedPipe|fs.ModeSocket|fs.ModeDevice|fs.ModeCharDevice|fs.ModeIrregular) != 0 {
		return model.KindSpecial
	}
	return model.KindFile
}

// BuildEntry materializes a model.Entry from a unix.Statx_t. Verbatim
// shape vs stdlib's buildEntry, but takes *unix.Statx_t directly (in
// addition to the fs.FileInfo adapter) so StatInfo can read the statx
// fields without going through the adapter's Sys() wrapper.
func BuildEntry(name string, fi fs.FileInfo, kind model.EntryKind, apparent bool, sx *unix.Statx_t) model.Entry {
	dev, ino, nlink, blocks, _ := StatInfo(sx)
	return model.Entry{
		Name:  name,
		Kind:  kind,
		Dev:   dev,
		Ino:   ino,
		Nlink: nlink,
		Mode:  fi.Mode(),
		Bytes: EntryBytes(kind, fi, blocks, apparent),
	}
}

// EntryBytes computes accounted bytes per SPEC § 3.1's mode table.
// Verbatim port from stdlib (intentional duplication).
func EntryBytes(kind model.EntryKind, fi fs.FileInfo, blocks int64, apparent bool) int64 {
	switch kind {
	case model.KindFile, model.KindSymlink:
		if apparent {
			return fi.Size()
		}
		return blocks * 512
	case model.KindSpecial:
		if apparent {
			return 0
		}
		return blocks * 512
	default:
		// KindDir shouldn't be passed to EntryBytes — directories never
		// go into DirBatch.Entries; they go to pendingSubdirs.
		return 0
	}
}

// DirBytes returns the directory's own self-bytes in the configured
// mode (SPEC § 3.1). Verbatim port from stdlib (intentional
// duplication).
func DirBytes(jobBlocks int64, apparent bool) int64 {
	if apparent {
		return 0
	}
	return jobBlocks
}

// IsPermDenied reports whether err is a permission-denied class.
func IsPermDenied(err error) bool {
	return errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) || errors.Is(err, fs.ErrPermission)
}

// IsNotFound reports whether err is a not-found class.
func IsNotFound(err error) bool {
	return errors.Is(err, syscall.ENOENT) || errors.Is(err, fs.ErrNotExist)
}

// IsCycle reports whether (dev, ino) matches any ancestor on job's
// recursion path OR the current job's own (dev, ino). The latter
// catches self-loops like `/r/loop -> .` (SPEC § 6.2 v3.2 fix).
// Verbatim port from stdlib.
func IsCycle(job model.DirJob, dev, ino uint64) bool {
	if dev == job.Dev && ino == job.Ino {
		return true
	}
	for _, a := range job.Ancestors {
		if a.Dev == dev && a.Ino == ino {
			return true
		}
	}
	return false
}

// OpenDirEINTR wraps unix.Open for a directory path with EINTR retry +
// walkCtx-aware bailout. Stdlib's os.Open retries EINTR transparently;
// raw unix.Open does not. After a SIGINT, we must check walkCtx
// between retries so cancellation isn't masked by repeated EINTRs.
func OpenDirEINTR(walkCtx context.Context, path string) (int, error) {
	for {
		fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.EINTR) {
			if walkCtx.Err() != nil {
				return 0, walkCtx.Err()
			}
			continue
		}
		return fd, err
	}
}
