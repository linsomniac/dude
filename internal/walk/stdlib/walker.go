package stdlib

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

	"github.com/jafo/dude/internal/model"
)

// readDirBatchSize is the chunk size SPEC § 6.2 step 4 mandates: the working
// DirBatch flushes with Continued: true every 4096 entries, capping per-job
// leaf memory at ~400 KB regardless of fanout.
const readDirBatchSize = 4096

// Walker is the Phase 1 portable filesystem walker built on the Go standard
// library. Per-WalkRoot it spins up a coordinator + N workers and processes
// directories per SPEC § 6.2.
//
// The zero value is not ready; use NewWalker.
type Walker struct {
	src     dirSource
	perm    func(path string)            // optional: first-EACCES sentinel hook (SPEC § 6.9)
	verbose func(path string, err error) // optional: per-path verbose logger for non-perm errors (SPEC § 10, --verbose)
}

// NewWalker returns a Walker that uses real OS syscalls.
func NewWalker() *Walker {
	return &Walker{src: osDirSource{}}
}

// newWalkerWithSource is the test constructor: substitute a fake dirSource
// to inject deterministic open/readdir/lstat errors.
func newWalkerWithSource(src dirSource) *Walker {
	return &Walker{src: src}
}

// SetPermReporter installs a callback that is invoked once per *unique*
// EACCES/EPERM path. The CLI wires it to ConsoleWriter.ReportPerm so the
// sentinel message prints exactly once per run (SPEC § 6.9, single-source
// note: counts come from ErrCounts.PermDenied, not from how often this is
// called). Safe to leave nil — tests do.
func (w *Walker) SetPermReporter(perm func(path string)) {
	w.perm = perm
}

// SetVerboseLogger installs a per-path logger called for non-permission
// walk errors (ENOENT mid-walk, other I/O). The CLI wires it to a closure
// that routes through ConsoleWriter.ReportVerbose — under --verbose every
// disappeared / I/O-errored entry is logged. EACCES does NOT go here; it
// already has the perm sentinel + per-path verbose path. Safe to leave nil.
func (w *Walker) SetVerboseLogger(verbose func(path string, err error)) {
	w.verbose = verbose
}

// WalkRoot drains a single root operand into the sink. The caller owns and
// closes the sink. SPEC § 6.2 / § 6.3.
func (w *Walker) WalkRoot(ctx context.Context, opts model.WalkOptions, root model.RootSpec, sink chan<- model.ReducerInput) error {
	walkCtx, walkCancel := context.WithCancel(ctx)
	defer walkCancel()

	workers := opts.Workers
	if workers <= 0 {
		workers = runtime.NumCPU()
	}

	coord := newCoordinator(walkCtx, workers)
	coord.AddInFlight(1)
	coord.Push(model.DirJob{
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
			w.workerLoop(walkCtx, opts, coord, sink, root.Dev)
		}()
	}
	wg.Wait()

	if err := coord.RootError(); err != nil {
		return err
	}
	if err := walkCtx.Err(); err != nil {
		// Reached if the caller's ctx was cancelled (or our own walkCancel
		// fired before workers finished — but defer is post-Wait, so this
		// only fires for caller-side cancel).
		return err
	}
	return nil
}

func (w *Walker) workerLoop(walkCtx context.Context, opts model.WalkOptions, coord *coordinator, sink chan<- model.ReducerInput, rootDev uint64) {
	for {
		job, ok := coord.Pop()
		if !ok {
			return
		}
		w.processJob(walkCtx, opts, coord, sink, job, rootDev)
		coord.Done()
	}
}

// processJob runs the per-job pipeline (SPEC § 6.2 steps 1-6). On
// cancellation (sendBatch returns false), it returns early without pushing
// children. On root-fatal errors, it records the error on the coordinator
// and returns.
//
// AIDEV-NOTE: every sink send goes through sendBatch, which selects on
// walkCtx.Done() so a stalled reducer + cancellation drains in bounded time
// (PHASE_1.md § 4.4 sink-send protocol; tested by
// TestCoordinatorFullSinkCancelBoundedDrain).
func (w *Walker) processJob(walkCtx context.Context, opts model.WalkOptions, coord *coordinator, sink chan<- model.ReducerInput, job model.DirJob, rootDev uint64) {
	isRoot := job.Depth == 0

	// Step 1: open the directory.
	handle, err := w.src.Open(job.Path)
	if err != nil {
		w.handleOpenErr(walkCtx, coord, sink, opts, job, isRoot, err)
		return
	}
	defer func() { _ = handle.Close() }()

	// pendingSubdirs accumulates subdir entries discovered during this job;
	// they are pushed AFTER the final batch is delivered (step 6).
	var (
		working     []model.Entry
		pending     []model.DirJob
		runningErrs model.ErrCounts
	)

	// Stream entries in chunks.
	for {
		chunk, readErr := handle.ReadDir(readDirBatchSize)
		// Process whatever came back first (ReadDir can return non-empty
		// chunk + io.EOF together).
		for _, de := range chunk {
			childPath := filepath.Join(job.Path, de.Name())
			fi, lerr := w.src.Lstat(childPath)
			if lerr != nil {
				// Step 3: classify per-entry metadata error.
				w.classifyMetadataErr(childPath, lerr, &runningErrs)
				continue
			}
			// PHASE_2.md § 4.2.4 step 2: --one-file-system check.
			// Directories with st_dev != rootDev are silently dropped
			// (SPEC § 3.6 / § 10 — no error counter, no verbose log).
			// Non-directory cross-fs entries are still accounted.
			kind := classifyKind(fi)
			if opts.OneFS && kind == model.KindDir {
				entryDev, _, _, _, _ := statInfo(fi)
				if entryDev != rootDev {
					continue
				}
			}
			// PHASE_2.md § 4.2.4 step 3: --exclude check (after Lstat,
			// after -x, before kind-specific accounting/queuing). Both
			// basename and root-relative path are tested.
			if opts.Excludes != nil {
				childRel := filepath.Join(job.RelPath, de.Name())
				if opts.Excludes.Match(childRel, de.Name()) {
					continue
				}
			}
			if kind == model.KindDir {
				dev, ino, _, rawBlocks, _ := statInfo(fi)
				pending = append(pending, model.DirJob{
					Path:    childPath,
					RelPath: filepath.Join(job.RelPath, de.Name()),
					Dev:     dev,
					Ino:     ino,
					// SPEC § 6.3 / types.go: Blocks is disk-mode BYTES,
					// not raw st_blocks sectors. Convert here so both
					// root-derived (CLI pre-stat) and walker-derived
					// (subdir pre-stat) DirJobs carry the same unit.
					Blocks:  rawBlocks * 512,
					Size:    fi.Size(),
					Depth:   job.Depth + 1,
					RootIdx: job.RootIdx,
					// Ancestors set at push time (step 6) so each sibling
					// gets its own copy.
				})
				continue
			}
			// Non-directory entry: build Entry and accumulate.
			entry := buildEntry(de.Name(), fi, kind, opts.ApparentSize)
			working = append(working, entry)

			// Step 4: 4096-cap flush.
			if len(working) >= readDirBatchSize {
				batch := model.DirBatch{
					DirPath:       job.Path,
					DirDev:        job.Dev,
					DirIno:        job.Ino,
					DirBytes:      dirBytes(job.Blocks, opts.ApparentSize),
					Depth:         job.Depth,
					RootIdx:       job.RootIdx,
					Entries:       working,
					SubdirCount:   0, // informational; only set on Continued: false
					Continued:     true,
					Errs:          runningErrs,
					ErrUnreadable: false,
				}
				if !w.sendBatch(walkCtx, sink, batch) {
					return // ctx cancelled
				}
				// Reset working batch + accumulated errors for the next
				// window (PHASE_1.md § 4.4: "after each Continued: true
				// emit, reset the running ErrCounts to zero so subsequent
				// batches carry only the errors accumulated in their
				// processing window").
				working = nil
				runningErrs = model.ErrCounts{}
			}
		}
		// Then check error.
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break // step 5a success
			}
			// Step 5b/5c: mid-readdir error.
			w.handleReaddirErr(walkCtx, coord, sink, opts, job, isRoot, readErr, working, pending, runningErrs)
			return
		}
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
		return // ctx cancelled before final delivered
	}

	// Step 6: push pending subdir jobs (AddInFlight before Push so the
	// in-flight invariant holds during the child's transit). SPEC § 6.2:
	// "If ctx cancels between the emit-block and the push loop, the
	// parent's batch is delivered ... and no children are scheduled."
	w.pushSubdirs(walkCtx, coord, job, pending)
}

// handleOpenErr handles the step-1 open-time error path. For root jobs, any
// error aborts the walk (SPEC § 6.2 step 1 root case). For non-root jobs,
// emit a single DirBatch with the right flags so the unreadable directory
// still appears as a row in the reducer's view.
//
// AIDEV-NOTE: root vs non-root error classification (SPEC § 6.2 step 1):
// root-fatal errors propagate to the CLI via coord.SetRootError; non-root
// errors emit a final DirBatch (with pre-stat'd self-bytes intact) so the
// row survives.
func (w *Walker) handleOpenErr(walkCtx context.Context, coord *coordinator, sink chan<- model.ReducerInput, opts model.WalkOptions, job model.DirJob, isRoot bool, openErr error) {
	if isRoot {
		coord.SetRootError(fmt.Errorf("open %q: %w", job.Path, openErr))
		return
	}

	var (
		errs       model.ErrCounts
		unreadable bool
		// SPEC § 6.2 step 1: EACCES preserves pre-stat'd self-bytes — the
		// dir is openable in principle, just refused permission, so the
		// row appears with its own size. ENOENT means the dir vanished
		// between the parent's enumeration and our open: emit a 0-byte
		// row (matches the "the row may still appear in output as a
		// 0-byte line" wording). Other I/O errors fall in the same bucket
		// — pre-stat data may be stale, so don't propagate it.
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

// handleReaddirErr handles the step-5b (EACCES/EPERM mid-readdir) and step-5c
// (ENOENT / other I/O) error paths. Roots abort; non-roots emit the final
// batch with the unflushed tail and the appropriate ErrCounts increment,
// then push any subdirs already discovered.
func (w *Walker) handleReaddirErr(walkCtx context.Context, coord *coordinator, sink chan<- model.ReducerInput, opts model.WalkOptions, job model.DirJob, isRoot bool, readErr error, working []model.Entry, pending []model.DirJob, runningErrs model.ErrCounts) {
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
		coord.SetRootError(fmt.Errorf("readdir %q: %w", job.Path, readErr))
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
	w.pushSubdirs(walkCtx, coord, job, pending)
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

func (w *Walker) pushSubdirs(walkCtx context.Context, coord *coordinator, parent model.DirJob, pending []model.DirJob) {
	if len(pending) == 0 {
		return
	}
	// Check ctx before doing any work — SPEC § 6.2: "If ctx cancels
	// between the emit-block and the push loop ... no children are
	// scheduled."
	if walkCtx.Err() != nil {
		return
	}
	// Build the child ancestors snapshot exactly once per parent: parent's
	// ancestors + parent's own (Dev, Ino). Append-copy so siblings don't
	// share backing storage (SPEC § 6.2 step 6).
	childAncestors := make([]model.DevIno, 0, len(parent.Ancestors)+1)
	childAncestors = append(childAncestors, parent.Ancestors...)
	childAncestors = append(childAncestors, model.DevIno{Dev: parent.Dev, Ino: parent.Ino})

	for _, c := range pending {
		// Recheck per-iteration so a wide fanout doesn't add O(fanout)
		// latency to cancel response.
		if walkCtx.Err() != nil {
			return
		}
		c.Ancestors = childAncestors // immutable; siblings share read-only
		coord.AddInFlight(1)
		coord.Push(c)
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

// classifyKind maps a FileInfo to model.EntryKind per SPEC § 3.1 / § 3.6.
// Directories surface as KindDir; symlinks as KindSymlink; FIFO / socket /
// block / char / irregular all collapse to KindSpecial; everything else is
// KindFile (regular).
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

// buildEntry materializes a model.Entry from an FS lookup. Bytes are
// computed per SPEC § 3.1: disk mode = st_blocks*512; apparent mode =
// st_size for regular files / symlinks, 0 for specials.
func buildEntry(name string, fi fs.FileInfo, kind model.EntryKind, apparent bool) model.Entry {
	dev, ino, nlink, blocks, _ := statInfo(fi)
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
		// KindDir shouldn't be passed to entryBytes — directories never go
		// into DirBatch.Entries; they go to pendingSubdirs.
		return 0
	}
}

// dirBytes returns the directory's own self-bytes in the configured mode
// (SPEC § 3.1). jobBlocks is already in BYTES (DirJob.Blocks /
// RootSpec.Blocks contract, types.go) — disk mode returns it as-is and
// apparent mode collapses to 0 (matches `du --apparent-size` on dirs).
func dirBytes(jobBlocks int64, apparent bool) int64 {
	if apparent {
		return 0
	}
	return jobBlocks
}

func isPermDenied(err error) bool {
	return errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) || errors.Is(err, fs.ErrPermission)
}

// Compile-time assertion that *Walker satisfies walk.Walker — without
// importing the parent package (which would create a cycle). The Walker
// interface signature is declared in internal/walk/walker.go and matches
// this method's signature.
var _ interface {
	WalkRoot(context.Context, model.WalkOptions, model.RootSpec, chan<- model.ReducerInput) error
} = (*Walker)(nil)
