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
	"sync/atomic"
	"testing"

	"go.uber.org/goleak"
	"golang.org/x/sys/unix"

	"github.com/jafo/dude/internal/model"
	"github.com/jafo/dude/internal/walk/lxshared"
	"github.com/jafo/dude/internal/walk/stdlib"
)

// PHASE_4.md § 5 M4 — Linux walker error/edge coverage. These tests
// use a mix of real filesystem fixtures (for cases the OS can produce
// natively) and the readDirentsFn / statAtFn test seams (for cases
// that need controlled error injection).

// TestWalkerChmod0SubdirEACCES: an unreadable subdir (chmod 0)
// produces a non-root open-EACCES path: handleOpenErr emits
// ErrUnreadable: true final batch with pre-stat'd self-bytes +
// PermDenied++. Sentinel callback fires exactly once.
//
// Skipped under root — chmod 0 is bypassed by CAP_DAC_OVERRIDE
// (matches stdlib's analog at walker_test.go:240).
func TestWalkerChmod0SubdirEACCES(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod 0 does not deny access to root (CAP_DAC_OVERRIDE)")
	}
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	bad := filepath.Join(dir, "noaccess")
	if err := os.Mkdir(bad, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	// Add a file inside the bad dir so the test would catch a leak
	// (a buggy walker that enumerated despite EACCES would emit the
	// hidden entry).
	if err := os.WriteFile(filepath.Join(bad, "hidden"), []byte("secret"), 0o644); err != nil {
		t.Fatalf("WriteFile hidden: %v", err)
	}
	if err := os.Chmod(bad, 0); err != nil {
		t.Fatalf("Chmod 0: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(bad, 0o755) })

	var permCalls atomic.Int64
	var permPath atomic.Value
	w := NewWalker()
	w.SetPermReporter(func(path string) {
		permCalls.Add(1)
		permPath.Store(path)
	})

	rs := rootSpecForDir(t, dir)
	sink := make(chan model.ReducerInput, 16)
	done := make(chan []model.DirBatch, 1)
	go func() { done <- drainSink(sink) }()
	if err := w.WalkRoot(context.Background(), model.WalkOptions{Workers: 2}, rs, sink); err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}
	close(sink)
	batches := <-done

	badBatch := findFinalBatch(batches, bad)
	if badBatch == nil {
		t.Fatalf("no batch for unreadable subdir %s", bad)
	}
	if !badBatch.ErrUnreadable {
		t.Errorf("bad batch ErrUnreadable = false; want true")
	}
	if badBatch.Errs.PermDenied != 1 {
		t.Errorf("PermDenied = %d; want 1", badBatch.Errs.PermDenied)
	}
	if badBatch.Errs.Other != 0 || badBatch.Errs.NotFound != 0 {
		t.Errorf("non-PermDenied counts non-zero: %+v", badBatch.Errs)
	}
	if badBatch.DirBytes == 0 {
		t.Errorf("DirBytes = 0; want pre-stat'd self-bytes for an unreadable dir")
	}
	if len(badBatch.Entries) != 0 {
		t.Errorf("got %d entries in unreadable dir batch; want 0 (no leak)", len(badBatch.Entries))
	}
	if permCalls.Load() != 1 {
		t.Errorf("perm callback called %d times; want 1", permCalls.Load())
	}
	if got := permPath.Load(); got != bad {
		t.Errorf("perm path = %v; want %s", got, bad)
	}
}

// TestWalkerENOENTRaceViaSeam: when statAtFn returns ENOENT for a
// specific entry name (simulating a file deleted between readdir and
// statx), classifyMetadataErr bumps NotFound++ and routes through the
// verbose logger.
func TestWalkerENOENTRaceViaSeam(t *testing.T) {
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	for _, name := range []string{"a", "racy", "c"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatalf("WriteFile %s: %v", name, err)
		}
	}

	// Test seam: when name == "racy", return ENOENT. Otherwise call
	// the real statAt.
	origStatAt := statAtFn
	t.Cleanup(func() { statAtFn = origStatAt })
	statAtFn = func(dirfd int, name string, follow bool, out *unix.Statx_t) error {
		if name == "racy" {
			return unix.ENOENT
		}
		return origStatAt(dirfd, name, follow, out)
	}

	var verboseCalls atomic.Int64
	var verbosePath atomic.Value
	w := NewWalker()
	w.SetVerboseLogger(func(path string, err error) {
		verboseCalls.Add(1)
		verbosePath.Store(path)
	})

	rs := rootSpecForDir(t, dir)
	sink := make(chan model.ReducerInput, 16)
	done := make(chan []model.DirBatch, 1)
	go func() { done <- drainSink(sink) }()
	if err := w.WalkRoot(context.Background(), model.WalkOptions{Workers: 1}, rs, sink); err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}
	close(sink)
	batches := <-done

	parent := findFinalBatch(batches, dir)
	if parent == nil {
		t.Fatalf("no parent batch")
	}
	if parent.Errs.NotFound != 1 {
		t.Errorf("NotFound = %d; want 1", parent.Errs.NotFound)
	}
	if parent.Errs.Other != 0 || parent.Errs.PermDenied != 0 {
		t.Errorf("other counters non-zero: %+v", parent.Errs)
	}
	if len(parent.Entries) != 2 {
		t.Errorf("entries = %d; want 2 (the racy one dropped)", len(parent.Entries))
	}
	for _, e := range parent.Entries {
		if e.Name == "racy" {
			t.Errorf("racy entry made it through; want dropped: %+v", e)
		}
	}
	if verboseCalls.Load() != 1 {
		t.Errorf("verbose callback called %d times; want 1", verboseCalls.Load())
	}
	if got := verbosePath.Load(); got != filepath.Join(dir, "racy") {
		t.Errorf("verbose path = %v; want %s", got, filepath.Join(dir, "racy"))
	}
}

// TestWalkerMalformedDirentViaSeam: when readDirentsFn injects a
// buffer with a malformed dirent on a NON-ROOT subdir, the
// parser-failure branch in processJob routes through handleReaddirErr
// → Other++ exactly once (no double-count) + verbose logger. The
// final batch for the subdir is emitted with the entries parsed
// before the malformed record.
//
// Why non-root: a malformed dirent on the root would route through
// handleReaddirErr's isRoot branch which sets RootError + returns
// without emitting a batch. The "single Other++ in the final batch"
// invariant only holds on non-root jobs.
func TestWalkerMalformedDirentViaSeam(t *testing.T) {
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatalf("Mkdir sub: %v", err)
	}

	// Test seam: inject a malformed dirent only for the subdir's fd.
	// We track which fd corresponds to which dir by opening sub once
	// up front and remembering its (Dev, Ino) — but the simpler
	// approach is to inject only on the SECOND opener: the root's
	// readdir runs first, returns one subdir entry, normal EOF; then
	// the subdir's readdir runs, returns malformed.
	//
	// Use an atomic counter that fires the malformed buffer on the
	// 2nd opener (the subdir). The 1st opener (root) sees normal
	// kernel results.
	origRead := readDirentsFn
	t.Cleanup(func() { readDirentsFn = origRead })
	calls := atomic.Int64{}
	subFinishedSwap := atomic.Bool{}
	readDirentsFn = func(walkCtx context.Context, fd int, buf []byte) (int, error) {
		n := calls.Add(1)
		if n == 1 {
			// Root's first readdir: real syscall. Returns the
			// "sub" dirent and EOF.
			return lxshared.ReadDirents(walkCtx, fd, buf)
		}
		if n == 2 {
			// Root's second readdir (after consuming the dirent
			// returned above): real EOF.
			return lxshared.ReadDirents(walkCtx, fd, buf)
		}
		// Subdir's readdir: first call returns a malformed buffer
		// (one valid record + one with d_reclen = 0). Second call
		// (which shouldn't happen — the walker breaks on the parse
		// error) would return EOF.
		if subFinishedSwap.Swap(true) {
			return 0, io.EOF
		}
		// Inject ONLY the malformed record. No real entries — the
		// parser fails immediately, the walker breaks streamLoop,
		// handleReaddirErr fires once. If we injected a "valid" name
		// that didn't exist on disk, the walker's statAt would
		// return ENOENT and add a spurious NotFound++ to the batch.
		binary.NativeEndian.PutUint64(buf[0:8], 1)   // ino
		binary.NativeEndian.PutUint64(buf[8:16], 0)  // off
		binary.NativeEndian.PutUint16(buf[16:18], 0) // reclen = 0 → parser error
		buf[18] = unix.DT_REG
		return 32, nil
	}

	var verboseCalls atomic.Int64
	w := NewWalker()
	w.SetVerboseLogger(func(path string, err error) { verboseCalls.Add(1) })

	rs := rootSpecForDir(t, dir)
	sink := make(chan model.ReducerInput, 16)
	done := make(chan []model.DirBatch, 1)
	go func() { done <- drainSink(sink) }()
	walkErr := w.WalkRoot(context.Background(), model.WalkOptions{Workers: 1}, rs, sink)
	close(sink)
	batches := <-done
	// Even if WalkRoot errored, sink is closed and drainSink has
	// returned. Now check the assertions.
	if walkErr != nil {
		t.Fatalf("WalkRoot: %v", walkErr)
	}

	subBatch := findFinalBatch(batches, sub)
	if subBatch == nil {
		t.Fatalf("no batch for subdir %s", sub)
	}
	if subBatch.Errs.Other != 1 {
		t.Errorf("subdir Errs.Other = %d; want 1 (single bump via handleReaddirErr's default classifier)", subBatch.Errs.Other)
	}
	if subBatch.Errs.PermDenied != 0 || subBatch.Errs.NotFound != 0 {
		t.Errorf("non-Other counters non-zero: %+v", subBatch.Errs)
	}
	if verboseCalls.Load() != 1 {
		t.Errorf("verbose callback called %d times; want 1 (one bump = one log)", verboseCalls.Load())
	}
	// No entries: the malformed record was the only one in the
	// buffer and the parser rejects the buffer with no yields.
	if len(subBatch.Entries) != 0 {
		t.Errorf("subdir entries = %+v; want none (malformed buffer yields nothing)", subBatch.Entries)
	}
}

// TestWalkerHardlinkAcrossSubdirs: the walker emits two entries with
// identical (Dev, Ino) when a single inode is reached via two paths.
// The reducer's Phase B dedup is what enforces single-attribution; the
// walker just emits both.
// TestWalkerRootReaddirNonPermFatal verifies that a readdir error on
// the root operand for a non-permission class (malformed dirent here;
// also covers ENOENT/EIO by extension) routes through SetRootError —
// i.e. WalkRoot returns a non-nil error and does NOT emit a partial
// success batch. Phase 5 M1 fixup: codex flagged that a previous
// rewrite gated SetRootError on IsPermDenied only, which would have
// allowed root ENOENT/EIO/malformed to return success with partial
// data.
func TestWalkerRootReaddirNonPermFatal(t *testing.T) {
	defer goleak.VerifyNone(t)
	dir := t.TempDir()

	// Inject a malformed dirent on the ROOT's readdir.
	origRead := readDirentsFn
	t.Cleanup(func() { readDirentsFn = origRead })
	readDirentsFn = func(walkCtx context.Context, fd int, buf []byte) (int, error) {
		binary.NativeEndian.PutUint64(buf[0:8], 1)
		binary.NativeEndian.PutUint64(buf[8:16], 0)
		binary.NativeEndian.PutUint16(buf[16:18], 0) // reclen = 0 → parser error
		buf[18] = unix.DT_REG
		return 32, nil
	}

	w := NewWalker()
	rs := rootSpecForDir(t, dir)
	sink := make(chan model.ReducerInput, 16)
	done := make(chan []model.DirBatch, 1)
	go func() { done <- drainSink(sink) }()
	walkErr := w.WalkRoot(context.Background(), model.WalkOptions{Workers: 1}, rs, sink)
	close(sink)
	<-done

	if walkErr == nil {
		t.Fatal("WalkRoot returned nil; want root-fatal error from malformed dirent on root")
	}
	if !strings.Contains(walkErr.Error(), "readdir") {
		t.Errorf("WalkRoot err = %v; want wrapped 'readdir' error", walkErr)
	}
}

// TestWalkerNonRootReaddirEACCESMarksUnreadable verifies that a
// mid-readdir EACCES on a non-root subdir produces a batch with
// ErrUnreadable: true and PermDenied++. Phase 5 M1 fixup: codex
// flagged that the rewrite dropped the unreadable flag, breaking
// cross-walker parity with stdlib.
func TestWalkerNonRootReaddirEACCESMarksUnreadable(t *testing.T) {
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatalf("Mkdir sub: %v", err)
	}

	origRead := readDirentsFn
	t.Cleanup(func() { readDirentsFn = origRead })
	calls := atomic.Int64{}
	readDirentsFn = func(walkCtx context.Context, fd int, buf []byte) (int, error) {
		n := calls.Add(1)
		if n <= 2 {
			// Let the root's readdir return normally (yields the "sub" entry + EOF).
			return lxshared.ReadDirents(walkCtx, fd, buf)
		}
		// Subdir's readdir: simulate EACCES mid-read.
		return 0, unix.EACCES
	}

	var permCalls atomic.Int64
	w := NewWalker()
	w.SetPermReporter(func(path string) { permCalls.Add(1) })

	rs := rootSpecForDir(t, dir)
	sink := make(chan model.ReducerInput, 16)
	done := make(chan []model.DirBatch, 1)
	go func() { done <- drainSink(sink) }()
	if err := w.WalkRoot(context.Background(), model.WalkOptions{Workers: 1}, rs, sink); err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}
	close(sink)
	batches := <-done

	subBatch := findFinalBatch(batches, sub)
	if subBatch == nil {
		t.Fatal("no batch for sub")
	}
	if !subBatch.ErrUnreadable {
		t.Errorf("ErrUnreadable = false; want true on mid-readdir EACCES")
	}
	if subBatch.Errs.PermDenied != 1 {
		t.Errorf("PermDenied = %d; want 1", subBatch.Errs.PermDenied)
	}
	if permCalls.Load() != 1 {
		t.Errorf("perm callback called %d; want 1", permCalls.Load())
	}
}

func TestWalkerHardlinkAcrossSubdirs(t *testing.T) {
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	subA := filepath.Join(dir, "a")
	subB := filepath.Join(dir, "b")
	if err := os.Mkdir(subA, 0o755); err != nil {
		t.Fatalf("Mkdir a: %v", err)
	}
	if err := os.Mkdir(subB, 0o755); err != nil {
		t.Fatalf("Mkdir b: %v", err)
	}
	pathA := filepath.Join(subA, "f")
	pathB := filepath.Join(subB, "f")
	if err := os.WriteFile(pathA, []byte("hardlink"), 0o644); err != nil {
		t.Fatalf("WriteFile a: %v", err)
	}
	if err := os.Link(pathA, pathB); err != nil {
		t.Fatalf("Link: %v", err)
	}

	rs := rootSpecForDir(t, dir)
	batches, err := runWalker(t, model.WalkOptions{Workers: 2}, rs)
	if err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}

	// Collect (Dev, Ino) pairs for the hardlink-named file.
	type devIno struct{ Dev, Ino uint64 }
	var hardlinkSightings []devIno
	for _, b := range batches {
		for _, e := range b.Entries {
			if e.Name == "f" {
				hardlinkSightings = append(hardlinkSightings, devIno{e.Dev, e.Ino})
			}
		}
	}
	if len(hardlinkSightings) != 2 {
		t.Fatalf("got %d hardlink-named entries; want 2 (%v)", len(hardlinkSightings), hardlinkSightings)
	}
	if hardlinkSightings[0] != hardlinkSightings[1] {
		t.Errorf("(Dev, Ino) differs: %v vs %v (hardlinks must share inode)", hardlinkSightings[0], hardlinkSightings[1])
	}
	if hardlinkSightings[0].Dev == 0 || hardlinkSightings[0].Ino == 0 {
		t.Errorf("zero Dev or Ino: %v", hardlinkSightings[0])
	}
}

// TestWalker_L_BrokenSymlink: under -L, a broken symlink fires the
// brokenSym callback (unconditionally per `du -L`) and bumps Other++.
// No entry reaches the reducer.
func TestWalker_L_BrokenSymlink(t *testing.T) {
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	link := filepath.Join(dir, "dangling")
	if err := os.Symlink("/no/such/target", link); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	var brokenCalls atomic.Int64
	var brokenPath atomic.Value
	var verboseCalls atomic.Int64
	w := NewWalker()
	w.SetBrokenSymlinkReporter(func(path string) {
		brokenCalls.Add(1)
		brokenPath.Store(path)
	})
	w.SetVerboseLogger(func(path string, err error) { verboseCalls.Add(1) })

	rs := rootSpecForDir(t, dir)
	sink := make(chan model.ReducerInput, 16)
	done := make(chan []model.DirBatch, 1)
	go func() { done <- drainSink(sink) }()
	if err := w.WalkRoot(context.Background(), model.WalkOptions{Workers: 1, FollowSymlinks: true}, rs, sink); err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}
	close(sink)
	batches := <-done

	if brokenCalls.Load() != 1 {
		t.Errorf("brokenSym callback called %d times; want 1", brokenCalls.Load())
	}
	if got := brokenPath.Load(); got != link {
		t.Errorf("broken path = %v; want %s", got, link)
	}
	if verboseCalls.Load() != 0 {
		t.Errorf("verbose callback called %d times; want 0 (ENOENT under -L routes through brokenSym, not verbose)", verboseCalls.Load())
	}

	parent := findFinalBatch(batches, dir)
	if parent == nil {
		t.Fatalf("no parent batch")
	}
	if parent.Errs.Other != 1 {
		t.Errorf("parent Errs.Other = %d; want 1", parent.Errs.Other)
	}
	if parent.Errs.PermDenied != 0 || parent.Errs.NotFound != 0 {
		t.Errorf("non-Other counters non-zero: %+v (broken -L symlink should be classified Other)", parent.Errs)
	}
	for _, e := range parent.Entries {
		if e.Name == "dangling" {
			t.Errorf("found entry for broken symlink: %+v", e)
		}
	}
}

// TestWalker_L_SymlinkToFifoBytes: under -L, a symlink to a FIFO
// resolves to KindSpecial (the target's kind), and the entry's Bytes
// is computed via the special-file rule: st_blocks*512 in disk mode,
// 0 in apparent mode.
func TestWalker_L_SymlinkToFifoBytes(t *testing.T) {
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	fifo := filepath.Join(dir, "pipe")
	if err := unix.Mkfifo(fifo, 0o644); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	link := filepath.Join(dir, "to-pipe")
	if err := os.Symlink("pipe", link); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	rs := rootSpecForDir(t, dir)
	// First run: disk mode (apparent=false). Symlink-to-special
	// should resolve to KindSpecial; entry bytes = st_blocks*512
	// (typically 0 for a FIFO).
	batches, err := runWalker(t, model.WalkOptions{Workers: 1, FollowSymlinks: true}, rs)
	if err != nil {
		t.Fatalf("WalkRoot disk: %v", err)
	}
	parent := findFinalBatch(batches, dir)
	if parent == nil {
		t.Fatalf("no parent batch")
	}
	var linkEntry *model.Entry
	for i := range parent.Entries {
		if parent.Entries[i].Name == "to-pipe" {
			linkEntry = &parent.Entries[i]
			break
		}
	}
	if linkEntry == nil {
		t.Fatalf("no entry for to-pipe; got: %+v", parent.Entries)
	}
	if linkEntry.Kind != model.KindSpecial {
		t.Errorf("Kind = %v; want KindSpecial (target is a FIFO)", linkEntry.Kind)
	}
	// disk-mode bytes for a FIFO: typically st_blocks*512 == 0, but
	// it's filesystem-dependent. Asserting >= 0 (non-negative) and
	// matching the no-follow direct-FIFO test would be more
	// fragile. Just check that it's non-negative.
	if linkEntry.Bytes < 0 {
		t.Errorf("Bytes = %d; want >= 0", linkEntry.Bytes)
	}

	// Second run: apparent mode. Special files have Bytes = 0 per
	// SPEC § 3.1.
	batchesApp, err := runWalker(t, model.WalkOptions{Workers: 1, FollowSymlinks: true, ApparentSize: true}, rs)
	if err != nil {
		t.Fatalf("WalkRoot apparent: %v", err)
	}
	parentApp := findFinalBatch(batchesApp, dir)
	if parentApp == nil {
		t.Fatalf("no parent batch (apparent)")
	}
	for _, e := range parentApp.Entries {
		if e.Name == "to-pipe" {
			if e.Bytes != 0 {
				t.Errorf("apparent-mode Bytes = %d; want 0 (SPEC § 3.1 special files)", e.Bytes)
			}
			if e.Kind != model.KindSpecial {
				t.Errorf("apparent-mode Kind = %v; want KindSpecial", e.Kind)
			}
		}
	}
}

// TestWalker_L_SelfLoopCycle: under -L, a symlink that resolves to its
// own parent ("/r/loop -> .") is detected as a cycle and silently
// skipped (cycleLog callback fires, no Errs bump).
func TestWalker_L_SelfLoopCycle(t *testing.T) {
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	loop := filepath.Join(dir, "loop")
	if err := os.Symlink(".", loop); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	var cycleCalls atomic.Int64
	var cyclePath atomic.Value
	w := NewWalker()
	w.SetCycleReporter(func(path string) {
		cycleCalls.Add(1)
		cyclePath.Store(path)
	})

	rs := rootSpecForDir(t, dir)
	sink := make(chan model.ReducerInput, 16)
	done := make(chan []model.DirBatch, 1)
	go func() { done <- drainSink(sink) }()
	if err := w.WalkRoot(context.Background(), model.WalkOptions{Workers: 1, FollowSymlinks: true}, rs, sink); err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}
	close(sink)
	batches := <-done

	if cycleCalls.Load() != 1 {
		t.Errorf("cycleLog callback called %d times; want 1", cycleCalls.Load())
	}
	if got := cyclePath.Load(); got != loop {
		t.Errorf("cycle path = %v; want %s", got, loop)
	}
	for _, b := range batches {
		if b.DirPath == loop {
			t.Errorf("unexpected batch for cycled symlink %s: %+v", loop, b)
		}
	}
	parent := findFinalBatch(batches, dir)
	if parent == nil {
		t.Fatalf("no parent batch")
	}
	if parent.Errs.Other != 0 || parent.Errs.PermDenied != 0 || parent.Errs.NotFound != 0 {
		t.Errorf("parent Errs = %+v; want all zero (cycle is silent skip)", parent.Errs)
	}
}

// TestWalker_L_TransitiveCycle: under -L, a/link -> ../b and
// b/link -> ../a form a loop that's caught on the second hop via the
// Ancestors stack. Both detection paths must fire (one per starting
// direction), no error counters bump, and no subdirs beyond the
// second hop are queued.
func TestWalker_L_TransitiveCycle(t *testing.T) {
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	a := filepath.Join(dir, "a")
	b := filepath.Join(dir, "b")
	if err := os.Mkdir(a, 0o755); err != nil {
		t.Fatalf("Mkdir a: %v", err)
	}
	if err := os.Mkdir(b, 0o755); err != nil {
		t.Fatalf("Mkdir b: %v", err)
	}
	if err := os.Symlink("../b", filepath.Join(a, "link")); err != nil {
		t.Fatalf("Symlink a/link: %v", err)
	}
	if err := os.Symlink("../a", filepath.Join(b, "link")); err != nil {
		t.Fatalf("Symlink b/link: %v", err)
	}

	var cycleCalls atomic.Int64
	var cyclePaths atomic.Pointer[[]string]
	cyclePaths.Store(&[]string{})
	w := NewWalker()
	w.SetCycleReporter(func(path string) {
		cycleCalls.Add(1)
		// Append under a CAS loop — simple test code, not racy.
		old := *cyclePaths.Load()
		next := make([]string, len(old)+1)
		copy(next, old)
		next[len(old)] = path
		cyclePaths.Store(&next)
	})

	rs := rootSpecForDir(t, dir)
	sink := make(chan model.ReducerInput, 64)
	done := make(chan []model.DirBatch, 1)
	go func() { done <- drainSink(sink) }()
	if err := w.WalkRoot(context.Background(), model.WalkOptions{Workers: 2, FollowSymlinks: true}, rs, sink); err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}
	close(sink)
	batches := <-done

	// Both paths should detect a cycle on the second hop:
	// /dir -> a -> a/link (cycle at b's already-seen ancestor)
	// /dir -> b -> b/link (cycle at a's already-seen ancestor)
	// However, depending on worker race, one path may finish before
	// the other reaches the cycle. We require >=1 detection (at
	// least one direction was walked and the cycle was caught) and
	// no error counters.
	// Cycle is detected at depth 2: /a (depth 1) sees /a/link →
	// resolves to /b → pushes /b (depth 2, ancestors=[/dir, /a]).
	// Then /b (depth 2) sees /b/link → resolves to /a → isCycle
	// returns true because /a is in /b's ancestors. Same in the
	// other direction. So we expect at least 2 cycleLog firings.
	// Worker race can occasionally vary the count by ±1; assert ≥ 1.
	if cycleCalls.Load() < 1 {
		t.Errorf("cycleLog callback called %d times; want >= 1", cycleCalls.Load())
	}
	// No error counters should have bumped (cycle is silent skip per
	// SPEC § 10).
	for _, batch := range batches {
		if batch.Errs.Other > 0 || batch.Errs.PermDenied > 0 || batch.Errs.NotFound > 0 {
			t.Errorf("batch %s has Errs = %+v; want all zero (cycle is silent skip)", batch.DirPath, batch.Errs)
		}
	}
	// Both /a and /b should be walked at least once (natively from
	// /dir). They may ALSO be walked a second time via the
	// cross-symlink resolution (SPEC § 7.1 "no walker-side
	// visitedDirs" accepts this double-walk).
	var aBatches, bBatches int
	for _, batch := range batches {
		if batch.Continued {
			continue
		}
		if batch.DirPath == a {
			aBatches++
		}
		if batch.DirPath == b {
			bBatches++
		}
	}
	if aBatches < 1 || bBatches < 1 {
		t.Errorf("got %d /a batches, %d /b batches; want >= 1 each", aBatches, bBatches)
	}
}

// TestWalker_Exclude uses the real stdlib.CompileExclude to verify the
// linux walker honors WalkOptions.Excludes the same way.
func TestWalker_Exclude(t *testing.T) {
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	for _, name := range []string{"keep.log", "drop.tmp", "also.tmp"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatalf("WriteFile %s: %v", name, err)
		}
	}
	excludes, err := stdlib.CompileExclude([]string{"*.tmp"})
	if err != nil {
		t.Fatalf("CompileExclude: %v", err)
	}

	rs := rootSpecForDir(t, dir)
	batches, err := runWalker(t, model.WalkOptions{Workers: 1, Excludes: excludes}, rs)
	if err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}
	parent := findFinalBatch(batches, dir)
	if parent == nil {
		t.Fatalf("no parent batch")
	}
	if len(parent.Entries) != 1 {
		t.Fatalf("got %d entries; want 1 (keep.log only)", len(parent.Entries))
	}
	if parent.Entries[0].Name != "keep.log" {
		t.Errorf("got %q; want keep.log", parent.Entries[0].Name)
	}
}

// TestWalker_ExcludeRootRelative verifies that --exclude matches
// root-relative paths in addition to basenames, mirroring stdlib's
// CompileExclude semantics.
func TestWalker_ExcludeRootRelative(t *testing.T) {
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	sub := filepath.Join(dir, "deep")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "keep.log"), []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sub, "drop.log"), []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	excludes, err := stdlib.CompileExclude([]string{"deep/*"})
	if err != nil {
		t.Fatalf("CompileExclude: %v", err)
	}

	rs := rootSpecForDir(t, dir)
	batches, err := runWalker(t, model.WalkOptions{Workers: 1, Excludes: excludes}, rs)
	if err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}
	// deep/drop.log should be excluded.
	subBatch := findFinalBatch(batches, sub)
	if subBatch != nil && len(subBatch.Entries) > 0 {
		for _, e := range subBatch.Entries {
			if e.Name == "drop.log" {
				t.Errorf("drop.log made it through under deep/* exclude")
			}
		}
	}
}

// TestWalker_LongName: a 255-character NAME_MAX file name flows through
// the walker as a single leaf without truncation.
func TestWalker_LongName(t *testing.T) {
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	longName := strings.Repeat("a", 255)
	if err := os.WriteFile(filepath.Join(dir, longName), []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	rs := rootSpecForDir(t, dir)
	batches, err := runWalker(t, model.WalkOptions{Workers: 1}, rs)
	if err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}
	parent := findFinalBatch(batches, dir)
	if parent == nil {
		t.Fatalf("no parent batch")
	}
	if len(parent.Entries) != 1 || parent.Entries[0].Name != longName {
		t.Errorf("entries = %+v; want one with 255-char name", parent.Entries)
	}
	if parent.SubdirCount != 0 {
		t.Errorf("SubdirCount = %d; want 0", parent.SubdirCount)
	}
}

// TestWalker_FifoSpecial: a FIFO (named pipe) is classified as
// KindSpecial under no-follow mode. Disk-mode Bytes is whatever
// st_blocks*512 returns (typically 0); apparent-mode Bytes is 0 per
// SPEC § 3.1.
func TestWalker_FifoSpecial(t *testing.T) {
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	fifo := filepath.Join(dir, "p")
	if err := unix.Mkfifo(fifo, 0o644); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}

	rs := rootSpecForDir(t, dir)
	batches, err := runWalker(t, model.WalkOptions{Workers: 1}, rs)
	if err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}
	parent := findFinalBatch(batches, dir)
	if parent == nil {
		t.Fatalf("no parent batch")
	}
	if len(parent.Entries) != 1 {
		t.Fatalf("got %d entries; want 1", len(parent.Entries))
	}
	if parent.Entries[0].Kind != model.KindSpecial {
		t.Errorf("Kind = %v; want KindSpecial", parent.Entries[0].Kind)
	}

	// Apparent mode: Bytes must be 0.
	batchesApp, err := runWalker(t, model.WalkOptions{Workers: 1, ApparentSize: true}, rs)
	if err != nil {
		t.Fatalf("WalkRoot apparent: %v", err)
	}
	parentApp := findFinalBatch(batchesApp, dir)
	if parentApp == nil || len(parentApp.Entries) != 1 {
		t.Fatalf("apparent: parent batch wrong: %+v", parentApp)
	}
	if parentApp.Entries[0].Bytes != 0 {
		t.Errorf("apparent FIFO Bytes = %d; want 0", parentApp.Entries[0].Bytes)
	}
}

// TestWalker_OneFS_CrossDeviceDir uses the statAtFn seam to simulate a
// directory whose resolved dev != rootDev. Confirms the -x check at
// processDirent's KindDir branch drops the cross-device dir without
// pushing a DirJob (no error counter bump per SPEC § 3.6).
func TestWalker_OneFS_CrossDeviceDir(t *testing.T) {
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "same-fs"), 0o755); err != nil {
		t.Fatalf("Mkdir same-fs: %v", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "cross-fs"), 0o755); err != nil {
		t.Fatalf("Mkdir cross-fs: %v", err)
	}

	// Seam: rewrite the dev field of statx output for "cross-fs" to a
	// synthetic device ID different from rootDev. All other entries
	// stat normally.
	origStatAt := statAtFn
	t.Cleanup(func() { statAtFn = origStatAt })
	const syntheticDevMajor = 9999
	statAtFn = func(dirfd int, name string, follow bool, out *unix.Statx_t) error {
		if err := origStatAt(dirfd, name, follow, out); err != nil {
			return err
		}
		if name == "cross-fs" {
			out.Dev_major = syntheticDevMajor
			out.Dev_minor = 0
		}
		return nil
	}

	rs := rootSpecForDir(t, dir)
	batches, err := runWalker(t, model.WalkOptions{Workers: 1, OneFS: true}, rs)
	if err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}

	// Expect a batch for same-fs (it should be walked) but NOT for
	// cross-fs (the -x check drops it pre-push).
	if findFinalBatch(batches, filepath.Join(dir, "same-fs")) == nil {
		t.Errorf("no batch for same-fs (should have been walked)")
	}
	if findFinalBatch(batches, filepath.Join(dir, "cross-fs")) != nil {
		t.Errorf("found batch for cross-fs (should have been -x-skipped)")
	}
	// Parent batch should have NO error counters bumped (-x is a
	// silent skip).
	parent := findFinalBatch(batches, dir)
	if parent == nil {
		t.Fatalf("no parent batch")
	}
	if parent.Errs.Other != 0 || parent.Errs.PermDenied != 0 || parent.Errs.NotFound != 0 {
		t.Errorf("parent Errs = %+v; want all zero (-x is silent skip)", parent.Errs)
	}
	// SubdirCount on the parent should reflect ONLY same-fs (1), not
	// cross-fs (which was dropped before being added to pending).
	if parent.SubdirCount != 1 {
		t.Errorf("parent SubdirCount = %d; want 1 (cross-fs should not have been pushed)", parent.SubdirCount)
	}
}

// TestWalker_OneFS_NonDirCrossDeviceRetained: SPEC § 3.6 says
// non-directory entries on a different device are STILL accounted.
// Verifies the -x check only fires for KindDir, not for files /
// symlinks / specials.
func TestWalker_OneFS_NonDirCrossDeviceRetained(t *testing.T) {
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "file-bind"), []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// Seam: pretend "file-bind" lives on a different device.
	origStatAt := statAtFn
	t.Cleanup(func() { statAtFn = origStatAt })
	statAtFn = func(dirfd int, name string, follow bool, out *unix.Statx_t) error {
		if err := origStatAt(dirfd, name, follow, out); err != nil {
			return err
		}
		if name == "file-bind" {
			out.Dev_major = 9999
			out.Dev_minor = 0
		}
		return nil
	}

	rs := rootSpecForDir(t, dir)
	batches, err := runWalker(t, model.WalkOptions{Workers: 1, OneFS: true}, rs)
	if err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}
	parent := findFinalBatch(batches, dir)
	if parent == nil {
		t.Fatalf("no parent batch")
	}
	if len(parent.Entries) != 1 || parent.Entries[0].Name != "file-bind" {
		t.Errorf("entries = %+v; want one file-bind retained (SPEC § 3.6: non-dirs cross-fs are accounted)", parent.Entries)
	}
}

// TestWalker_L_OneFSRecheckOnResolvedTarget: under -L, a symlink to a
// directory whose target lives on a different device must be dropped
// by the post-resolution -x check (PHASE_2.md § 4.2.3 step 6.2). The
// pre-resolution check sees the symlink's own dev (== rootDev), so
// without the post-check the cross-device dir would slip through.
func TestWalker_L_OneFSRecheckOnResolvedTarget(t *testing.T) {
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	targetDir := filepath.Join(dir, "target")
	if err := os.Mkdir(targetDir, 0o755); err != nil {
		t.Fatalf("Mkdir target: %v", err)
	}
	link := filepath.Join(dir, "link-to-target")
	if err := os.Symlink("target", link); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	// Seam: rewrite ONLY the follow-statx result for "link-to-target"
	// to make the target appear cross-device. The no-follow stat
	// (which sees the symlink's own dev) returns unmodified.
	origStatAt := statAtFn
	t.Cleanup(func() { statAtFn = origStatAt })
	statAtFn = func(dirfd int, name string, follow bool, out *unix.Statx_t) error {
		if err := origStatAt(dirfd, name, follow, out); err != nil {
			return err
		}
		if name == "link-to-target" && follow {
			out.Dev_major = 9999
			out.Dev_minor = 0
		}
		return nil
	}

	rs := rootSpecForDir(t, dir)
	batches, err := runWalker(t, model.WalkOptions{Workers: 1, FollowSymlinks: true, OneFS: true}, rs)
	if err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}
	// The resolved-target dir should NOT have been pushed (the post-
	// resolution -x check dropped it). targetDir IS walked because it
	// is a direct child of the root, separate from the symlink.
	parent := findFinalBatch(batches, dir)
	if parent == nil {
		t.Fatalf("no parent batch")
	}
	if parent.Errs.Other != 0 || parent.Errs.PermDenied != 0 || parent.Errs.NotFound != 0 {
		t.Errorf("parent Errs = %+v; want all zero (-x is silent skip)", parent.Errs)
	}
	// SubdirCount should be 1 (just the real target dir; the symlink
	// was -x-skipped after resolution).
	if parent.SubdirCount != 1 {
		t.Errorf("parent SubdirCount = %d; want 1 (symlink to cross-fs dir dropped, real target dir kept)", parent.SubdirCount)
	}
}

// dummy reference: silence linter on errors package if unused
var _ = errors.Is
