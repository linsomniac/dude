//go:build linux && uring

package uring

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

	"github.com/jafo/dude/internal/iouring"
	"github.com/jafo/dude/internal/model"
	"github.com/jafo/dude/internal/walk"
	"github.com/jafo/dude/internal/walk/coord"
	"github.com/jafo/dude/internal/walk/lxshared"
)

// readDirBatchSize matches stdlib/linux: SPEC § 6.2 step 4 mandates a
// 4096-entry flush boundary regardless of the walker implementation.
const readDirBatchSize = 4096

// Walker is the Phase 5 io_uring walker. Per-WalkRoot it probes
// io_uring availability; on failure, silently delegates to the
// fallback walker (typically internal/walk/linux.Walker).
//
// AIDEV-NOTE: The control flow is byte-for-byte the same as
// linux.Walker. Per-entry mechanics (batched IORING_OP_STATX vs
// synchronous unix.Statx) are the only divergence. The conformance
// matrix in cmd/dude/e2e_test.go is the regression gate.
//
// The zero value is not ready; use NewWalker.
type Walker struct {
	fallback walk.Walker

	perm      func(path string)
	verbose   func(path string, err error)
	brokenSym func(path string)
	cycleLog  func(path string)
}

// NewWalker constructs a uring walker that falls back to `fallback`
// when the runtime kernel probe fails. The CLI wires fallback =
// linux.NewWalker() (PHASE_5.md § 4.13).
func NewWalker(fallback walk.Walker) *Walker {
	return &Walker{fallback: fallback}
}

// SetPermReporter / SetVerboseLogger / SetBrokenSymlinkReporter /
// SetCycleReporter forward to the fallback walker too (so the
// fallback's callbacks match if Probe fails).
func (w *Walker) SetPermReporter(perm func(path string)) {
	w.perm = perm
	if w.fallback != nil {
		w.fallback.SetPermReporter(perm)
	}
}
func (w *Walker) SetVerboseLogger(verbose func(path string, err error)) {
	w.verbose = verbose
	if w.fallback != nil {
		w.fallback.SetVerboseLogger(verbose)
	}
}
func (w *Walker) SetBrokenSymlinkReporter(broken func(path string)) {
	w.brokenSym = broken
	if w.fallback != nil {
		w.fallback.SetBrokenSymlinkReporter(broken)
	}
}
func (w *Walker) SetCycleReporter(cycle func(path string)) {
	w.cycleLog = cycle
	if w.fallback != nil {
		w.fallback.SetCycleReporter(cycle)
	}
}

// WalkRoot drains one root operand. SPEC § 6.2 / § 6.3.
//
// AIDEV-NOTE: Probe verifies BOTH io_uring_setup AND IORING_OP_STATX
// at WalkRoot start. On failure we silently delegate to the fallback
// walker (per SPEC § 13 Phase 5). The fallback fires exactly once
// per WalkRoot (NOT per worker, NOT per dir).
func (w *Walker) WalkRoot(ctx context.Context, opts model.WalkOptions, root model.RootSpec, sink chan<- model.ReducerInput) error {
	if !probeFn() {
		if w.verbose != nil {
			w.verbose(root.Path, errors.New("io_uring unavailable; falling back to linux walker"))
		}
		if w.fallback == nil {
			return errors.New("io_uring unavailable and no fallback walker configured")
		}
		return w.fallback.WalkRoot(ctx, opts, root, sink)
	}

	// Probe statx separately — io_uring is one capability, but the
	// statx syscall itself could also be missing (very unusual, but
	// guard for parity with the linux walker).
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
		Path:    root.Path,
		Dev:     root.Dev,
		Ino:     root.Ino,
		Blocks:  root.Blocks,
		Size:    root.Size,
		Depth:   0,
		RootIdx: root.Idx,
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

// workerLoop allocates the per-worker io_uring.Ring + heap-allocated
// batch arrays ONCE on goroutine entry and reuses them across every
// directory the worker processes.
//
// AIDEV-NOTE: pathBufs, statxOut, reqBuf, dbuf MUST be heap-allocated
// (via make([]T, N)), NOT declared as local-variable arrays. The
// kernel reads/writes these asynchronously during SubmitStatxBatch's
// io_uring_enter; goroutine stack growth during the syscall would
// otherwise invalidate the pointers. Heap addresses are stable under
// Go's non-moving GC. Plus runtime.KeepAlive in SubmitStatxBatch
// anchors the request slice for the GC's benefit.
func (w *Walker) workerLoop(walkCtx context.Context, opts model.WalkOptions, c *coord.Coordinator, sink chan<- model.ReducerInput, rootDev uint64) {
	ring, err := iouring.New(uint32(iouring.StatxBatchSize))
	if err != nil {
		c.SetRootError(fmt.Errorf("io_uring_setup: %w", err))
		return
	}
	defer func() { _ = ring.Close() }()

	var (
		getdentsBuf [lxshared.GetdentsBufSize]byte
		statxBuf    unix.Statx_t
	)
	// Heap-allocated per-worker arenas; kernel reads/writes into
	// these during SubmitStatxBatch.
	pathBufs := make([][unix.NAME_MAX + 1]byte, iouring.StatxBatchSize)
	statxOut := make([]unix.Statx_t, iouring.StatxBatchSize)
	reqBuf := make([]iouring.StatxRequest, iouring.StatxBatchSize)
	dbuf := make([]storedDirent, iouring.StatxBatchSize)

	for {
		job, ok := c.Pop()
		if !ok {
			return
		}
		w.processJob(walkCtx, opts, c, sink, job, rootDev, ring, getdentsBuf[:], &statxBuf, pathBufs, statxOut, reqBuf, dbuf)
		c.Done()
	}
}

// storedDirent is a per-batch copy of (Ino, Type, Name) — Name is
// COPIED out of the getdents buffer because the buffer is overwritten
// when we re-read it for the next batch within the same processJob
// loop. (lxshared.Dirent's Name points into the getdents buffer; we
// need a stable copy until the CQE is matched and the entry built.)
type storedDirent struct {
	Ino  uint64
	Type uint8
	Name string
}

// processJob runs the per-job pipeline (SPEC § 6.2 steps 1-6) — same
// shape as linux.Walker.processJob, with the inner "iterate dirents,
// call statx per dirent" loop replaced by "collect up to
// statxBatchSize dirents, submit one batch, reap, classify CQEs in
// batch-local order."
//
// AIDEV-NOTE: Cancellation is checked BETWEEN batches (top of
// streamLoop and after each ReapCompletions). NOT mid-batch: a
// SubmitStatxBatch in flight cannot be safely abandoned (it would
// race the kernel's writes into pathBufs / statxOut against ring
// teardown). The batch is at most 256 entries; cancellation latency
// is single-digit milliseconds. Matches Phase 4's "syscall-in-flight
// cannot be ctx-cancelled" carve-out.
func (w *Walker) processJob(walkCtx context.Context, opts model.WalkOptions, c *coord.Coordinator, sink chan<- model.ReducerInput, job model.DirJob, rootDev uint64, ring *iouring.Ring, getdentsBuf []byte, statxBuf *unix.Statx_t, pathBufs [][unix.NAME_MAX + 1]byte, statxOut []unix.Statx_t, reqBuf []iouring.StatxRequest, dbuf []storedDirent) {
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

streamLoop:
	for {
		if walkCtx.Err() != nil {
			return
		}
		n, gerr := readDirentsFn(walkCtx, dirfd, getdentsBuf)
		if n > 0 {
			// Consume one getdents chunk in successive batches of
			// up to StatxBatchSize dirents. ParseDirents returns
			// bytesConsumed so we can resume from the right offset.
			consumed := 0
			for consumed < n {
				// Phase 5 M2: CQ must be empty before each submit.
				// (Walker drains in ReapCompletions; defensive
				// no-op here.)

				filled := 0
				overlong := false
				_, bc, perr := lxshared.ParseDirents(getdentsBuf[consumed:n], n-consumed, func(d lxshared.Dirent) bool {
					if walkCtx.Err() != nil {
						return false
					}
					if filled >= iouring.StatxBatchSize {
						return false // batch full; redeliver on next round
					}
					// Reject overlong names rather than silently
					// truncating. Linux NAME_MAX = 255; a kernel-
					// emitted dirent that exceeds this is malformed.
					// We surface this as a parser-class error so
					// the walker abandons the dir via the same code
					// path as a zero-d_reclen record (single Other++
					// via handleReaddirErr's default branch).
					if len(d.Name) > unix.NAME_MAX {
						overlong = true
						return false
					}
					// Pin path bytes into our per-batch arena +
					// null-terminate.
					nb := copy(pathBufs[filled][:unix.NAME_MAX], d.Name)
					pathBufs[filled][nb] = 0
					// Copy dirent fields out of the getdents buffer
					// (Name will be invalidated by the next read).
					dbuf[filled] = storedDirent{
						Ino:  d.Ino,
						Type: d.Type,
						Name: string(d.Name),
					}
					reqBuf[filled] = iouring.StatxRequest{
						Dirfd:    int32(dirfd),
						Path:     &pathBufs[filled][0],
						Flags:    lxshared.StatxFlagsNoFollow,
						Mask:     lxshared.StatxMask,
						Out:      &statxOut[filled],
						UserData: uint64(filled),
					}
					filled++
					return true
				})
				if perr != nil {
					readErr = perr
					break streamLoop
				}
				if overlong {
					readErr = fmt.Errorf("malformed dirent: name exceeds NAME_MAX (%d) in %q", unix.NAME_MAX, job.Path)
					break streamLoop
				}
				if filled == 0 {
					consumed += bc
					if walkCtx.Err() != nil {
						return
					}
					continue
				}

				// Blocking submit-and-wait. Codex M3 finding #1:
				// io_uring_enter failure leaves the ring in an
				// unknown state — pending SQEs may still be in
				// flight against our buffers. Treat as root-fatal
				// (close+abandon the WalkRoot) rather than reusing
				// the ring.
				if err := ring.SubmitStatxBatch(reqBuf[:filled]); err != nil {
					c.SetRootError(fmt.Errorf("io_uring submit (job %q): %w", job.Path, err))
					return
				}

				// Reap and classify ALL CQEs in this batch. Codex M3
				// finding #2: validate the CQE UserData index AND
				// require the kernel reported exactly `filled`
				// completions (we asked for min_complete=filled via
				// IORING_ENTER_GETEVENTS, so the kernel guarantees
				// at least filled CQEs are ready before
				// SubmitStatxBatch returns). A mismatch indicates
				// ring corruption; treat as root-fatal.
				stopOnCancel := false
				var protocolErr error
				reaped := ring.ReapCompletions(func(cqe iouring.CQE) bool {
					if cqe.UserData >= uint64(filled) {
						protocolErr = fmt.Errorf("io_uring CQE UserData=%d out of bounds for batch size %d", cqe.UserData, filled)
						return false
					}
					idx := int(cqe.UserData)
					sd := dbuf[idx]
					childPath := filepath.Join(job.Path, sd.Name)
					if cqe.Res < 0 {
						w.classifyMetadataErr(childPath, syscall.Errno(-cqe.Res), &runningErrs)
						return true // keep draining
					}
					// Per-CQE mask validation — kernel can succeed
					// (Res==0) while clearing required mask bits.
					if err := lxshared.ValidateStatxMask(&statxOut[idx]); err != nil {
						w.classifyMetadataErr(childPath, err, &runningErrs)
						return true
					}
					if stop := w.classifyAndAccumulate(walkCtx, sink, job, rootDev, opts, dirfd, &statxOut[idx], sd, statxBuf, &working, &pending, &runningErrs); stop {
						stopOnCancel = true
					}
					return true
				})
				if protocolErr != nil {
					c.SetRootError(protocolErr)
					return
				}
				if reaped != filled {
					c.SetRootError(fmt.Errorf("io_uring reaped %d CQEs for batch of %d in %q", reaped, filled, job.Path))
					return
				}
				if stopOnCancel {
					return // cancellation during a 4096-flush sendBatch
				}

				consumed += bc
				if walkCtx.Err() != nil {
					return
				}
			}
		}
		if gerr != nil {
			if errors.Is(gerr, io.EOF) {
				break streamLoop
			}
			readErr = gerr
			break streamLoop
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

// classifyAndAccumulate runs the per-entry classification + traversal
// + accumulation logic that linux.Walker.processDirent runs AFTER its
// statx call. The statx data lives in statxOut[idx]; this is called
// per CQE with a stable (already-validated) statx_t.
//
// Returns true if a flush-time sendBatch was cancelled (caller should
// abandon the job).
func (w *Walker) classifyAndAccumulate(walkCtx context.Context, sink chan<- model.ReducerInput, job model.DirJob, rootDev uint64, opts model.WalkOptions, dirfd int, sx *unix.Statx_t, sd storedDirent, scratchSx *unix.Statx_t, working *[]model.Entry, pending *[]model.DirJob, runningErrs *model.ErrCounts) bool {
	name := sd.Name
	fi := lxshared.StatxFileInfo{Sx: sx, NameStr: name}
	kind := lxshared.ClassifyKind(fi)

	if opts.OneFS && kind == model.KindDir {
		entryDev, _, _, _, _ := lxshared.StatInfo(sx)
		if entryDev != rootDev {
			return false
		}
	}

	if opts.Excludes != nil {
		childRel := filepath.Join(job.RelPath, name)
		if opts.Excludes.Match(childRel, name) {
			return false
		}
	}

	// -L target follow: synchronous (not batched) via lxshared.StatAt.
	// Symlinks are typically <5% of entries; batching the follow path
	// would double the SQE-prep surface for marginal benefit.
	if opts.FollowSymlinks && kind == model.KindSymlink {
		if err := statAtFn(dirfd, name, true, scratchSx); err != nil {
			childPath := filepath.Join(job.Path, name)
			switch {
			case lxshared.IsPermDenied(err):
				if w.perm != nil {
					w.perm(childPath)
				}
				runningErrs.PermDenied++
			case lxshared.IsNotFound(err):
				if w.brokenSym != nil {
					w.brokenSym(childPath)
				}
				runningErrs.Other++
			default:
				runningErrs.Other++
				if w.verbose != nil {
					w.verbose(childPath, err)
				}
			}
			return false
		}
		fi = lxshared.StatxFileInfo{Sx: scratchSx, NameStr: name}
		kind = lxshared.ClassifyKind(fi)
		sx = scratchSx
	}

	if kind == model.KindDir {
		dev, ino, _, rawBlocks, _ := lxshared.StatInfo(sx)
		if opts.FollowSymlinks && opts.OneFS && dev != rootDev {
			return false
		}
		childPath := filepath.Join(job.Path, name)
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
			Blocks:  rawBlocks * 512,
			Size:    int64(sx.Size),
			Depth:   job.Depth + 1,
			RootIdx: job.RootIdx,
		})
		return false
	}

	entry := lxshared.BuildEntry(name, fi, kind, opts.ApparentSize, sx)
	*working = append(*working, entry)

	// 4096-cap flush.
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

// --- Walker-receiver helpers (verbatim from linux/walker.go;
// PHASE_5.md § 4.5 intentional duplication, conformance tests are the
// regression gate).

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

// Compile-time assertion that *Walker satisfies walk.Walker — without
// importing the parent package (which would create a cycle).
var _ interface {
	WalkRoot(context.Context, model.WalkOptions, model.RootSpec, chan<- model.ReducerInput) error
} = (*Walker)(nil)
