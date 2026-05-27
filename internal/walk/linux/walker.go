//go:build linux

package linux

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/jafo/dude/internal/model"
	"github.com/jafo/dude/internal/walk/coord"
)

// readDirBatchSize matches stdlib's: SPEC § 6.2 step 4 mandates a 4096-
// entry flush boundary regardless of the walker implementation.
const readDirBatchSize = 4096

// Walker is the Phase 4 Linux fast-path filesystem walker built on
// unix.Getdents (raw dirent64 parsing) and unix.Statx (minimal field
// mask). Per-WalkRoot it spins up a coord.Coordinator + N workers and
// processes directories per SPEC § 6.2.
//
// AIDEV-NOTE: The control flow (open -> stream -> flush at 4096 ->
// final batch -> push subdirs; error classification at step 1/3/5;
// cancellation via select on walkCtx) is byte-for-byte the same as
// stdlib.Walker. Per-entry mechanics (Getdents vs ReadDir, Statx vs
// Lstat) are the only divergence — and they live in getdents.go /
// statx.go behind narrow function boundaries so the conformance
// contract is easy to verify (SPEC § 11.3 / PHASE_4.md § 6 DoD).
//
// The zero value is not ready; use NewWalker.
type Walker struct {
	perm      func(path string)
	verbose   func(path string, err error)
	brokenSym func(path string)
	cycleLog  func(path string)
}

// NewWalker returns a Walker that uses unix.Getdents + unix.Statx.
func NewWalker() *Walker {
	return &Walker{}
}

// SetPermReporter, SetVerboseLogger, SetBrokenSymlinkReporter,
// SetCycleReporter mirror stdlib.Walker exactly (PHASE_2.md § 4.2.3).
// CLI wiring in cmd/dude (Phase 4 M3) calls them in the same order as
// it does for stdlib.
func (w *Walker) SetPermReporter(perm func(path string))                { w.perm = perm }
func (w *Walker) SetVerboseLogger(verbose func(path string, err error)) { w.verbose = verbose }
func (w *Walker) SetBrokenSymlinkReporter(broken func(path string))     { w.brokenSym = broken }
func (w *Walker) SetCycleReporter(cycle func(path string))              { w.cycleLog = cycle }

// WalkRoot drains a single root operand into the sink. SPEC § 6.2 / § 6.3.
func (w *Walker) WalkRoot(ctx context.Context, opts model.WalkOptions, root model.RootSpec, sink chan<- model.ReducerInput) error {
	// Probe for statx(2) availability before scheduling any work. On
	// pre-4.11 kernels or under syscall filtering (seccomp), statx
	// returns ENOSYS. Without this probe the walker would treat every
	// entry as a per-entry Other error and return a "successful" walk
	// with zero totals — a silent correctness regression. Fail fast
	// with a descriptive error so the CLI can surface it.
	//
	// AIDEV-NOTE: ENOSYS is the only error we treat as fatal here.
	// EPERM is overloaded (could be syscall filter OR filesystem
	// permission), so we let the per-entry path handle it normally.
	// The probe uses mask=0 (we don't care about the data) on a path
	// the kernel always knows about (AT_FDCWD + "/").
	var probe unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, "/", 0, 0, &probe); errors.Is(err, unix.ENOSYS) {
		return fmt.Errorf("statx(2) not supported by this kernel; use --walker=stdlib: %w", err)
	}

	walkCtx, walkCancel := context.WithCancel(ctx)
	defer walkCancel()

	workers := opts.Workers
	if workers <= 0 {
		workers = runtime.NumCPU()
	}

	c := coord.New(walkCtx, workers)
	c.AddInFlight(1)
	c.Push(model.DirJob{
		Path:      root.Path,
		Dev:       root.Dev,
		Ino:       root.Ino,
		Blocks:    root.Blocks,
		Size:      root.Size,
		Depth:     0,
		RootIdx:   root.Idx,
		Ancestors: nil,
	})

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.workerLoop(walkCtx, opts, c, sink, root.Dev)
		}()
	}
	wg.Wait()

	if err := c.RootError(); err != nil {
		return err
	}
	if err := walkCtx.Err(); err != nil {
		return err
	}
	return nil
}

// workerLoop allocates its per-worker reusable buffers ONCE (here, on
// goroutine entry) and reuses them across every directory the worker
// processes. Go's escape analysis decides stack-vs-heap; we contract
// only that the allocation happens once per worker, not once per
// directory. No sync.Pool, no shared state across workers.
//
// AIDEV-NOTE: getdentsBuf and statxBuf MUST be per-worker, not per-job.
// Per-job allocation would defeat the whole Phase 4 win — the perf goal
// is a small constant number of allocations per WalkRoot call, not per
// entry. The benchmark in bench/walker_bench_test.go (Phase 4 M5)
// surfaces the per-entry allocation profile via b.ReportAllocs().
func (w *Walker) workerLoop(walkCtx context.Context, opts model.WalkOptions, c *coord.Coordinator, sink chan<- model.ReducerInput, rootDev uint64) {
	var (
		getdentsBuf [getdentsBufSize]byte
		statxBuf    unix.Statx_t
	)
	for {
		job, ok := c.Pop()
		if !ok {
			return
		}
		w.processJob(walkCtx, opts, c, sink, job, rootDev, getdentsBuf[:], &statxBuf)
		c.Done()
	}
}

// processJob runs the per-job pipeline (SPEC § 6.2 steps 1-6).
//
// AIDEV-NOTE: O_NOFOLLOW is deliberately OMITTED from the dir open.
// Under -L the walker enqueues DirJobs whose Path is the symlink path
// (the entry-level resolver already validated the kind via statx with
// follow); when we open that path here, we MUST follow the link to
// reach the target. Cycle protection lives in the Ancestors stack.
func (w *Walker) processJob(walkCtx context.Context, opts model.WalkOptions, c *coord.Coordinator, sink chan<- model.ReducerInput, job model.DirJob, rootDev uint64, getdentsBuf []byte, statxBuf *unix.Statx_t) {
	isRoot := job.Depth == 0

	// Step 1: open the directory.
	dirfd, err := openDirEINTR(walkCtx, job.Path)
	if err != nil {
		w.handleOpenErr(walkCtx, c, sink, opts, job, isRoot, err)
		return
	}
	defer func() { _ = unix.Close(dirfd) }()

	var (
		working     []model.Entry
		pending     []model.DirJob
		runningErrs model.ErrCounts
		readErr     error
	)

	// Stream entries in chunks via repeated Getdents calls.
streamLoop:
	for {
		if walkCtx.Err() != nil {
			return // cancellation: stop the loop without emitting
		}
		n, gerr := readDirentsFn(walkCtx, dirfd, getdentsBuf)
		if n > 0 {
			cancelled := false
			_, perr := parseDirents(getdentsBuf, n, func(d dirent) bool {
				if walkCtx.Err() != nil {
					cancelled = true
					return false
				}
				stop := w.processDirent(walkCtx, opts, sink, job, rootDev, dirfd, statxBuf, d, &working, &pending, &runningErrs)
				return !stop
			})
			if cancelled {
				return
			}
			if perr != nil && !errors.Is(perr, io.EOF) {
				// Malformed dirent — surface as a walk error on this dir
				// and abandon further enumeration. handleReaddirErr
				// classifies and increments runningErrs.Other exactly
				// once via its default branch (since perr is not
				// EACCES/EPERM/ENOENT), then emits the final batch with
				// whatever entries we managed to process. We do NOT
				// bump runningErrs here — that would double-count.
				readErr = perr
				break streamLoop
			}
		}
		if gerr != nil {
			if errors.Is(gerr, io.EOF) {
				break streamLoop // step 5a success
			}
			readErr = gerr
			break streamLoop // step 5b/5c handled below
		}
	}

	if readErr != nil && !errors.Is(readErr, io.EOF) {
		w.handleReaddirErr(walkCtx, c, sink, opts, job, isRoot, readErr, working, pending, runningErrs)
		return
	}

	// Step 5a: emit the final batch (success).
	finalBatch := model.DirBatch{
		DirPath:       job.Path,
		DirDev:        job.Dev,
		DirIno:        job.Ino,
		DirBytes:      dirBytes(job.Blocks, opts.ApparentSize),
		Depth:         job.Depth,
		RootIdx:       job.RootIdx,
		Entries:       working,
		SubdirCount:   len(pending),
		Continued:     false,
		Errs:          runningErrs,
		ErrUnreadable: false,
	}
	if !w.sendBatch(walkCtx, sink, finalBatch) {
		return
	}

	// Step 6: push pending subdirs.
	w.pushSubdirs(walkCtx, c, job, pending)
}

// processDirent runs the per-entry pipeline (SPEC § 6.2 step 3-4: statx
// -> classify -> -x/--exclude/-L -> accumulate -> flush at 4096).
// Returns true if the caller should stop the dirent loop (ctx cancelled
// during a flush).
func (w *Walker) processDirent(walkCtx context.Context, opts model.WalkOptions, sink chan<- model.ReducerInput, job model.DirJob, rootDev uint64, dirfd int, sxBuf *unix.Statx_t, d dirent, working *[]model.Entry, pending *[]model.DirJob, runningErrs *model.ErrCounts) bool {
	name := string(d.Name)

	// AIDEV-NOTE: childPath (filepath.Join(job.Path, name)) is built
	// LAZILY — only at error sites, the -L diagnostic paths, and the
	// dir-queue site. The leaf hot path (regular file -> buildEntry ->
	// accumulate) never builds it. Stat goes through (dirfd, name) so
	// no full path is needed for the syscall itself.

	// Step 3: statx the entry (no-follow by default; under -L the
	// symlink branch below does a second follow-call).
	if err := statAtFn(dirfd, name, false, sxBuf); err != nil {
		w.classifyMetadataErr(filepath.Join(job.Path, name), err, runningErrs)
		return false
	}
	fi := statxFileInfo{sx: sxBuf, name: name}
	kind := classifyKind(fi)

	// PHASE_2.md § 4.2.4 step 2: --one-file-system check.
	if opts.OneFS && kind == model.KindDir {
		entryDev, _, _, _, _ := statInfo(sxBuf)
		if entryDev != rootDev {
			return false
		}
	}

	// PHASE_2.md § 4.2.4 step 3: --exclude check.
	if opts.Excludes != nil {
		childRel := filepath.Join(job.RelPath, name)
		if opts.Excludes.Match(childRel, name) {
			return false
		}
	}

	// PHASE_2.md § 4.2.3 / § 4.2.4 step 4: -L target resolution.
	if opts.FollowSymlinks && kind == model.KindSymlink {
		// Second statx, this time following the symlink. Reuses the
		// same sxBuf — the no-follow result is no longer needed.
		if err := statAtFn(dirfd, name, true, sxBuf); err != nil {
			childPath := filepath.Join(job.Path, name)
			switch {
			case isPermDenied(err):
				if w.perm != nil {
					w.perm(childPath)
				}
				runningErrs.PermDenied++
			case isNotFound(err):
				emitBrokenSymlinkErr(w, childPath)
				runningErrs.Other++
			default:
				runningErrs.Other++
				if w.verbose != nil {
					w.verbose(childPath, err)
				}
			}
			return false
		}
		fi = statxFileInfo{sx: sxBuf, name: name}
		kind = classifyKind(fi)
	}

	if kind == model.KindDir {
		dev, ino, _, rawBlocks, _ := statInfo(sxBuf)
		// -L re-check -x against the resolved target's dev (PHASE_2.md
		// § 4.2.3 step 6.2). The earlier -x check saw a symlink's own
		// dev, not the target's.
		if opts.FollowSymlinks && opts.OneFS && dev != rootDev {
			return false
		}
		childPath := filepath.Join(job.Path, name)
		// -L cycle check: resolved (dev, ino) must not match any
		// ancestor or the current job's own (PHASE_2.md § 4.2.3 step
		// 6.1).
		if opts.FollowSymlinks {
			if isCycle(job, dev, ino) {
				if w.cycleLog != nil {
					w.cycleLog(childPath)
				}
				return false
			}
		}
		*pending = append(*pending, model.DirJob{
			Path:    childPath,
			RelPath: filepath.Join(job.RelPath, name),
			Dev:     dev,
			Ino:     ino,
			// SPEC § 6.3 / types.go: Blocks is disk-mode BYTES, not raw
			// st_blocks sectors. Convert here so both root-derived (CLI
			// pre-stat) and walker-derived (subdir pre-stat) DirJobs
			// carry the same unit.
			Blocks:  rawBlocks * 512,
			Size:    int64(sxBuf.Size),
			Depth:   job.Depth + 1,
			RootIdx: job.RootIdx,
			// Ancestors set at push time in pushSubdirs.
		})
		return false
	}

	// Non-directory entry: build Entry and accumulate. childPath is
	// intentionally NOT built — it's not needed for the leaf row.
	entry := buildEntry(name, fi, kind, opts.ApparentSize, sxBuf)
	*working = append(*working, entry)

	// Step 4: 4096-cap flush.
	if len(*working) >= readDirBatchSize {
		batch := model.DirBatch{
			DirPath:       job.Path,
			DirDev:        job.Dev,
			DirIno:        job.Ino,
			DirBytes:      dirBytes(job.Blocks, opts.ApparentSize),
			Depth:         job.Depth,
			RootIdx:       job.RootIdx,
			Entries:       *working,
			SubdirCount:   0,
			Continued:     true,
			Errs:          *runningErrs,
			ErrUnreadable: false,
		}
		if !w.sendBatch(walkCtx, sink, batch) {
			return true // cancelled
		}
		*working = nil
		*runningErrs = model.ErrCounts{}
	}
	return false
}

// handleOpenErr handles the step-1 open-time error path. Verbatim port
// from stdlib's handleOpenErr (PHASE_4.md § 4.5: intentional duplication
// for cross-walker conformance; the conformance tests are the regression
// gate).
//
// AIDEV-NOTE: root vs non-root error classification (SPEC § 6.2 step 1):
// root-fatal errors propagate to the CLI via c.SetRootError; non-root
// errors emit a final DirBatch (with pre-stat'd self-bytes intact) so
// the row survives.
func (w *Walker) handleOpenErr(walkCtx context.Context, c *coord.Coordinator, sink chan<- model.ReducerInput, opts model.WalkOptions, job model.DirJob, isRoot bool, openErr error) {
	if isRoot {
		c.SetRootError(fmt.Errorf("open %q: %w", job.Path, openErr))
		return
	}

	var (
		errs       model.ErrCounts
		unreadable bool
		selfBytes  int64
		isPermDeny = isPermDenied(openErr)
		isNotExist = errors.Is(openErr, syscall.ENOENT) || errors.Is(openErr, fs.ErrNotExist)
	)
	switch {
	case isPermDeny:
		errs.PermDenied++
		unreadable = true
		selfBytes = dirBytes(job.Blocks, opts.ApparentSize)
		if w.perm != nil {
			w.perm(job.Path)
		}
	case isNotExist:
		errs.NotFound++
		if w.verbose != nil {
			w.verbose(job.Path, openErr)
		}
	default:
		errs.Other++
		if w.verbose != nil {
			w.verbose(job.Path, openErr)
		}
	}

	batch := model.DirBatch{
		DirPath:       job.Path,
		DirDev:        job.Dev,
		DirIno:        job.Ino,
		DirBytes:      selfBytes,
		Depth:         job.Depth,
		RootIdx:       job.RootIdx,
		Entries:       nil,
		SubdirCount:   0,
		Continued:     false,
		Errs:          errs,
		ErrUnreadable: unreadable,
	}
	_ = w.sendBatch(walkCtx, sink, batch)
}

// handleReaddirErr handles the step-5b (EACCES/EPERM mid-readdir),
// step-5c (ENOENT / other I/O), and Phase 4's malformed-dirent error
// paths. Verbatim port from stdlib's handleReaddirErr (PHASE_4.md § 4.5
// intentional duplication).
func (w *Walker) handleReaddirErr(walkCtx context.Context, c *coord.Coordinator, sink chan<- model.ReducerInput, opts model.WalkOptions, job model.DirJob, isRoot bool, readErr error, working []model.Entry, pending []model.DirJob, runningErrs model.ErrCounts) {
	var unreadable bool
	switch {
	case isPermDenied(readErr):
		runningErrs.PermDenied++
		unreadable = true
		if w.perm != nil {
			w.perm(job.Path)
		}
	case errors.Is(readErr, syscall.ENOENT) || errors.Is(readErr, fs.ErrNotExist):
		runningErrs.NotFound++
		if w.verbose != nil {
			w.verbose(job.Path, readErr)
		}
	default:
		runningErrs.Other++
		if w.verbose != nil {
			w.verbose(job.Path, readErr)
		}
	}

	if isRoot {
		c.SetRootError(fmt.Errorf("readdir %q: %w", job.Path, readErr))
		return
	}

	batch := model.DirBatch{
		DirPath:       job.Path,
		DirDev:        job.Dev,
		DirIno:        job.Ino,
		DirBytes:      dirBytes(job.Blocks, opts.ApparentSize),
		Depth:         job.Depth,
		RootIdx:       job.RootIdx,
		Entries:       working,
		SubdirCount:   len(pending),
		Continued:     false,
		Errs:          runningErrs,
		ErrUnreadable: unreadable,
	}
	if !w.sendBatch(walkCtx, sink, batch) {
		return
	}
	w.pushSubdirs(walkCtx, c, job, pending)
}

func (w *Walker) classifyMetadataErr(path string, err error, errs *model.ErrCounts) {
	switch {
	case isPermDenied(err):
		errs.PermDenied++
		if w.perm != nil {
			w.perm(path)
		}
	case errors.Is(err, syscall.ENOENT) || errors.Is(err, fs.ErrNotExist):
		errs.NotFound++
		if w.verbose != nil {
			w.verbose(path, err)
		}
	default:
		errs.Other++
		if w.verbose != nil {
			w.verbose(path, err)
		}
	}
}

func (w *Walker) pushSubdirs(walkCtx context.Context, c *coord.Coordinator, parent model.DirJob, pending []model.DirJob) {
	if len(pending) == 0 {
		return
	}
	if walkCtx.Err() != nil {
		return
	}
	childAncestors := make([]model.DevIno, 0, len(parent.Ancestors)+1)
	childAncestors = append(childAncestors, parent.Ancestors...)
	childAncestors = append(childAncestors, model.DevIno{Dev: parent.Dev, Ino: parent.Ino})

	for _, child := range pending {
		if walkCtx.Err() != nil {
			return
		}
		child.Ancestors = childAncestors
		c.AddInFlight(1)
		c.Push(child)
	}
}

func (w *Walker) sendBatch(walkCtx context.Context, sink chan<- model.ReducerInput, batch model.DirBatch) bool {
	select {
	case sink <- batch:
		return true
	case <-walkCtx.Done():
		return false
	}
}

// classifyKind maps an fs.FileInfo to model.EntryKind per SPEC § 3.1 /
// § 3.6. Verbatim port from stdlib (intentional duplication per
// PHASE_4.md § 4.5).
func classifyKind(fi fs.FileInfo) model.EntryKind {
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

// buildEntry materializes a model.Entry from a unix.Statx_t. Verbatim
// shape vs stdlib's buildEntry, but takes *unix.Statx_t directly (in
// addition to the fs.FileInfo adapter) so statInfo can read the
// statx fields without going through the adapter's Sys() wrapper.
func buildEntry(name string, fi fs.FileInfo, kind model.EntryKind, apparent bool, sx *unix.Statx_t) model.Entry {
	dev, ino, nlink, blocks, _ := statInfo(sx)
	return model.Entry{
		Name:  name,
		Kind:  kind,
		Dev:   dev,
		Ino:   ino,
		Nlink: nlink,
		Mode:  fi.Mode(),
		Bytes: entryBytes(kind, fi, blocks, apparent),
	}
}

// entryBytes computes accounted bytes per SPEC § 3.1's mode table.
// Verbatim port from stdlib (intentional duplication).
func entryBytes(kind model.EntryKind, fi fs.FileInfo, blocks int64, apparent bool) int64 {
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
		// KindDir shouldn't be passed to entryBytes — directories never
		// go into DirBatch.Entries; they go to pendingSubdirs.
		return 0
	}
}

// dirBytes returns the directory's own self-bytes in the configured
// mode (SPEC § 3.1). Verbatim port from stdlib (intentional duplication).
func dirBytes(jobBlocks int64, apparent bool) int64 {
	if apparent {
		return 0
	}
	return jobBlocks
}

func isPermDenied(err error) bool {
	return errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) || errors.Is(err, fs.ErrPermission)
}

func isNotFound(err error) bool {
	return errors.Is(err, syscall.ENOENT) || errors.Is(err, fs.ErrNotExist)
}

// emitBrokenSymlinkErr emits the unconditional `cannot access X: No
// such file or directory` message via the walker's brokenSym callback
// (PHASE_2.md § 4.2.3 step 2). Verbatim port from stdlib.
func emitBrokenSymlinkErr(w *Walker, path string) {
	if w.brokenSym != nil {
		w.brokenSym(path)
	}
}

// isCycle reports whether (dev, ino) matches any ancestor on job's
// recursion path OR the current job's own (dev, ino). The latter
// catches self-loops like `/r/loop -> .` (SPEC § 6.2 v3.2 fix).
// Verbatim port from stdlib.
func isCycle(job model.DirJob, dev, ino uint64) bool {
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

// openDirEINTR wraps unix.Open for a directory path with EINTR retry +
// walkCtx-aware bailout. Stdlib's os.Open retries EINTR transparently;
// raw unix.Open does not. After a SIGINT, we must check walkCtx
// between retries so cancellation isn't masked by repeated EINTRs.
func openDirEINTR(walkCtx context.Context, path string) (int, error) {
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

// Compile-time assertion that *Walker satisfies walk.Walker — without
// importing the parent package (which would create a cycle). The Walker
// interface signature is declared in internal/walk/walker.go.
var _ interface {
	WalkRoot(context.Context, model.WalkOptions, model.RootSpec, chan<- model.ReducerInput) error
} = (*Walker)(nil)
