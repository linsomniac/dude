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
	"github.com/jafo/dude/internal/walk/lxshared"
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
// Lstat) are the only divergence — and they live in lxshared's dirent
// parser / statx wrapper behind narrow function boundaries so the
// conformance contract is easy to verify (SPEC § 11.3 / PHASE_4.md § 6
// DoD).
//
// AIDEV-NOTE: Phase 5 M1 extracted the pure helpers (parseDirents,
// statx mask + validation, statxFileInfo adapter, classifyKind,
// buildEntry, entryBytes, dirBytes, isPermDenied, isNotFound, isCycle,
// openDirEINTR) to internal/walk/lxshared so the io_uring walker
// (internal/walk/uring) can share them. The linux walker's behavior
// is unchanged; the test seams (ReadDirentsFn, StatAtFn) now live
// in lxshared.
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
		getdentsBuf [lxshared.GetdentsBufSize]byte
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
	dirfd, err := lxshared.OpenDirEINTR(walkCtx, job.Path)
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
			// Phase 5 M1: ParseDirents now returns (records,
			// bytesConsumed, err). The linux walker ignores
			// bytesConsumed (only the uring walker needs it for batch
			// resumption); yield-false returns nil error instead of
			// io.EOF, so the malformed-dirent check is now an
			// unconditional perr != nil.
			_, _, perr := lxshared.ParseDirents(getdentsBuf, n, func(d lxshared.Dirent) bool {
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
			if perr != nil {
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
		DirBytes:      lxshared.DirBytes(job.Blocks, opts.ApparentSize),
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
func (w *Walker) processDirent(walkCtx context.Context, opts model.WalkOptions, sink chan<- model.ReducerInput, job model.DirJob, rootDev uint64, dirfd int, sxBuf *unix.Statx_t, d lxshared.Dirent, working *[]model.Entry, pending *[]model.DirJob, runningErrs *model.ErrCounts) bool {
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
	fi := lxshared.StatxFileInfo{Sx: sxBuf, NameStr: name}
	kind := lxshared.ClassifyKind(fi)

	// PHASE_2.md § 4.2.4 step 2: --one-file-system check.
	if opts.OneFS && kind == model.KindDir {
		entryDev, _, _, _, _ := lxshared.StatInfo(sxBuf)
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
			case lxshared.IsPermDenied(err):
				if w.perm != nil {
					w.perm(childPath)
				}
				runningErrs.PermDenied++
			case lxshared.IsNotFound(err):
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
		fi = lxshared.StatxFileInfo{Sx: sxBuf, NameStr: name}
		kind = lxshared.ClassifyKind(fi)
	}

	if kind == model.KindDir {
		dev, ino, _, rawBlocks, _ := lxshared.StatInfo(sxBuf)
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
			if lxshared.IsCycle(job, dev, ino) {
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
	entry := lxshared.BuildEntry(name, fi, kind, opts.ApparentSize, sxBuf)
	*working = append(*working, entry)

	// Step 4: 4096-cap flush.
	if len(*working) >= readDirBatchSize {
		batch := model.DirBatch{
			DirPath:       job.Path,
			DirDev:        job.Dev,
			DirIno:        job.Ino,
			DirBytes:      lxshared.DirBytes(job.Blocks, opts.ApparentSize),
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
		isPermDeny = lxshared.IsPermDenied(openErr)
		isNotExist = errors.Is(openErr, syscall.ENOENT) || errors.Is(openErr, fs.ErrNotExist)
	)
	switch {
	case isPermDeny:
		errs.PermDenied++
		unreadable = true
		selfBytes = lxshared.DirBytes(job.Blocks, opts.ApparentSize)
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

// handleReaddirErr handles step-5 readdir errors: step-5b (EACCES),
// step-5c (ENOENT / other I/O), and Phase 4's malformed-dirent error
// path (default branch -> Other++). Verbatim port from stdlib's
// handleReaddirErr (PHASE_4.md § 4.5 intentional duplication).
//
// AIDEV-NOTE: root-fatal is unconditional once classification has run —
// ANY readdir error on the root operand (EACCES, ENOENT, EIO, malformed
// dirent) becomes a root error and aborts the WalkRoot. A previous
// rewrite gated SetRootError behind IsPermDenied; that allowed root
// ENOENT/EIO to return a "success" batch with partial data, regressing
// the SPEC § 3.5 contract.
func (w *Walker) handleReaddirErr(walkCtx context.Context, c *coord.Coordinator, sink chan<- model.ReducerInput, opts model.WalkOptions, job model.DirJob, isRoot bool, readErr error, working []model.Entry, pending []model.DirJob, runningErrs model.ErrCounts) {
	var unreadable bool
	switch {
	case lxshared.IsPermDenied(readErr):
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
		DirBytes:      lxshared.DirBytes(job.Blocks, opts.ApparentSize),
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

	// Even on a readdir error, push the subdirs we already collected
	// before the error fired (those were enumerated successfully).
	w.pushSubdirs(walkCtx, c, job, pending)
}

func (w *Walker) classifyMetadataErr(path string, err error, errs *model.ErrCounts) {
	switch {
	case lxshared.IsPermDenied(err):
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

// emitBrokenSymlinkErr emits the unconditional `cannot access X: No
// such file or directory` message via the walker's brokenSym callback
// (PHASE_2.md § 4.2.3 step 2). Stays in the linux package because it
// threads w.brokenSym (walker-receiver state).
func emitBrokenSymlinkErr(w *Walker, path string) {
	if w.brokenSym != nil {
		w.brokenSym(path)
	}
}

// Compile-time assertion that *Walker satisfies walk.Walker — without
// importing the parent package (which would create a cycle). The Walker
// interface signature is declared in internal/walk/walker.go.
var _ interface {
	WalkRoot(context.Context, model.WalkOptions, model.RootSpec, chan<- model.ReducerInput) error
} = (*Walker)(nil)
