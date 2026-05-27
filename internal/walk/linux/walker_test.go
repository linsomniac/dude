//go:build linux

package linux

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"go.uber.org/goleak"
	"golang.org/x/sys/unix"

	"github.com/jafo/dude/internal/model"
)

// rootSpecForDir builds a model.RootSpec for a directory by pre-statting
// it via os.Lstat — mirroring the CLI's responsibility in main.go.
func rootSpecForDir(t *testing.T, path string) model.RootSpec {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("Lstat root: %v", err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("root Sys() is not *syscall.Stat_t")
	}
	return model.RootSpec{
		Path:   path,
		Idx:    0,
		Dev:    uint64(st.Dev),
		Ino:    uint64(st.Ino),
		Blocks: int64(st.Blocks) * 512,
		Size:   fi.Size(),
		Kind:   model.KindDir,
	}
}

// drainSink reads everything off `sink` into a slice until close. Called
// from a goroutine; returns when sink is closed.
func drainSink(sink <-chan model.ReducerInput) []model.DirBatch {
	var out []model.DirBatch
	for v := range sink {
		if b, ok := v.(model.DirBatch); ok {
			out = append(out, b)
		}
	}
	return out
}

// runWalker spins up a Walker, drives WalkRoot, and returns the batches
// + any error. The caller owns the workers count via opts.
func runWalker(t *testing.T, opts model.WalkOptions, root model.RootSpec) ([]model.DirBatch, error) {
	t.Helper()
	w := NewWalker()
	sink := make(chan model.ReducerInput, 1024)
	doneBatches := make(chan []model.DirBatch, 1)
	go func() { doneBatches <- drainSink(sink) }()

	err := w.WalkRoot(context.Background(), opts, root, sink)
	close(sink)
	return <-doneBatches, err
}

// findBatch returns the final-batch (Continued: false) for the given
// path, or nil if none.
func findFinalBatch(batches []model.DirBatch, path string) *model.DirBatch {
	for i := range batches {
		if !batches[i].Continued && batches[i].DirPath == path {
			return &batches[i]
		}
	}
	return nil
}

// TestWalkerEmptyDir: empty directory emits exactly one final batch
// with Entries == nil and SubdirCount == 0.
func TestWalkerEmptyDir(t *testing.T) {
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	rs := rootSpecForDir(t, dir)

	batches, err := runWalker(t, model.WalkOptions{Workers: 2}, rs)
	if err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}
	if len(batches) != 1 {
		t.Fatalf("got %d batches; want 1", len(batches))
	}
	if batches[0].Continued {
		t.Fatalf("only batch is Continued: true; want false")
	}
	if len(batches[0].Entries) != 0 {
		t.Fatalf("Entries len = %d; want 0", len(batches[0].Entries))
	}
	if batches[0].SubdirCount != 0 {
		t.Fatalf("SubdirCount = %d; want 0", batches[0].SubdirCount)
	}
}

// TestWalkerSingleFile: one file emits one final batch with one Entry.
func TestWalkerSingleFile(t *testing.T) {
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a"), []byte("hi"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	rs := rootSpecForDir(t, dir)

	batches, err := runWalker(t, model.WalkOptions{Workers: 2}, rs)
	if err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}
	final := findFinalBatch(batches, dir)
	if final == nil {
		t.Fatalf("no final batch for %s", dir)
	}
	if len(final.Entries) != 1 {
		t.Fatalf("entries = %d; want 1", len(final.Entries))
	}
	e := final.Entries[0]
	if e.Name != "a" || e.Kind != model.KindFile {
		t.Errorf("entry = %+v", e)
	}
	if e.Dev == 0 || e.Ino == 0 {
		t.Errorf("(dev,ino) = (%d,%d); want nonzero", e.Dev, e.Ino)
	}
}

// TestWalkerMultipleFiles: N files all reach the reducer.
func TestWalkerMultipleFiles(t *testing.T) {
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	names := []string{"alpha", "beta", "gamma", "delta", "epsilon"}
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}
	rs := rootSpecForDir(t, dir)

	batches, err := runWalker(t, model.WalkOptions{Workers: 4}, rs)
	if err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}
	final := findFinalBatch(batches, dir)
	if final == nil {
		t.Fatalf("no final batch for %s", dir)
	}
	if got := len(final.Entries); got != len(names) {
		t.Fatalf("entries = %d; want %d", got, len(names))
	}
	seen := map[string]bool{}
	for _, e := range final.Entries {
		seen[e.Name] = true
	}
	for _, n := range names {
		if !seen[n] {
			t.Errorf("missing entry %q in batch", n)
		}
	}
}

// TestWalkerSubdirectory: a child directory becomes its own DirJob; the
// reducer sees a parent batch (with SubdirCount=1) and a child batch.
func TestWalkerSubdirectory(t *testing.T) {
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	sub := filepath.Join(dir, "child")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sub, "file"), []byte("data"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	rs := rootSpecForDir(t, dir)

	batches, err := runWalker(t, model.WalkOptions{Workers: 2}, rs)
	if err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}
	parent := findFinalBatch(batches, dir)
	if parent == nil {
		t.Fatalf("no final batch for parent %s", dir)
	}
	if parent.SubdirCount != 1 {
		t.Fatalf("parent SubdirCount = %d; want 1", parent.SubdirCount)
	}
	child := findFinalBatch(batches, sub)
	if child == nil {
		t.Fatalf("no final batch for child %s", sub)
	}
	if len(child.Entries) != 1 || child.Entries[0].Name != "file" {
		t.Fatalf("child entries = %+v", child.Entries)
	}
	// Parent batch must arrive in time for the worker to schedule the
	// child; we can't assert ordering at the test level (workers race),
	// but both must appear in the batch list.
}

// TestWalkerBigDirSplit: a directory with > readDirBatchSize entries
// emits at least one Continued: true batch plus a final batch.
func TestWalkerBigDirSplit(t *testing.T) {
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	// Create readDirBatchSize + 5 files so we span at least one flush
	// boundary.
	const N = readDirBatchSize + 5
	for i := 0; i < N; i++ {
		path := filepath.Join(dir, fileNameForIdx(i))
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatalf("WriteFile %d: %v", i, err)
		}
	}
	rs := rootSpecForDir(t, dir)

	batches, err := runWalker(t, model.WalkOptions{Workers: 2}, rs)
	if err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}
	var totalEntries int
	var continuedCount, finalCount int
	for _, b := range batches {
		if b.DirPath != dir {
			continue
		}
		totalEntries += len(b.Entries)
		if b.Continued {
			continuedCount++
		} else {
			finalCount++
		}
	}
	if totalEntries != N {
		t.Errorf("total entries = %d; want %d", totalEntries, N)
	}
	if continuedCount < 1 {
		t.Errorf("got 0 Continued batches; want >= 1 for %d entries (flush size %d)", N, readDirBatchSize)
	}
	if finalCount != 1 {
		t.Errorf("got %d final batches; want exactly 1", finalCount)
	}
}

// TestWalkerCancellationGoLeakClean: a long-running walk cancelled
// mid-flight returns context.Canceled and leaves no goroutines.
func TestWalkerCancellationGoLeakClean(t *testing.T) {
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	// Make a tree wide enough that cancellation can fire mid-walk.
	for i := 0; i < 32; i++ {
		sub := filepath.Join(dir, fileNameForIdx(i))
		if err := os.Mkdir(sub, 0o755); err != nil {
			t.Fatalf("Mkdir: %v", err)
		}
		for j := 0; j < 32; j++ {
			if err := os.WriteFile(filepath.Join(sub, fileNameForIdx(j)), nil, 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
		}
	}
	rs := rootSpecForDir(t, dir)

	w := NewWalker()
	sink := make(chan model.ReducerInput, 8) // small buffer to encourage backpressure
	doneBatches := make(chan []model.DirBatch, 1)
	go func() { doneBatches <- drainSink(sink) }()

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- w.WalkRoot(ctx, model.WalkOptions{Workers: 4}, rs, sink) }()

	// Cancel shortly after start; the walk may have finished or be in
	// flight. Either outcome is acceptable; the test asserts the
	// goroutine-leak invariant.
	time.Sleep(5 * time.Millisecond)
	cancel()

	err := <-errCh
	close(sink)
	<-doneBatches

	// err is either nil (walk finished before cancel) or context.Canceled.
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("WalkRoot err = %v; want nil or context.Canceled", err)
	}
}

// TestWalkerNonexistentRoot: WalkRoot on a missing path returns the
// open error (not a sentinel; the CLI converts it to exit 1).
func TestWalkerNonexistentRoot(t *testing.T) {
	defer goleak.VerifyNone(t)
	rs := model.RootSpec{
		Path: "/no/such/dir/should/exist/anywhere",
		Idx:  0,
		Kind: model.KindDir,
	}
	w := NewWalker()
	sink := make(chan model.ReducerInput, 4)
	doneBatches := make(chan []model.DirBatch, 1)
	go func() { doneBatches <- drainSink(sink) }()

	err := w.WalkRoot(context.Background(), model.WalkOptions{Workers: 1}, rs, sink)
	close(sink)
	<-doneBatches

	if err == nil {
		t.Fatal("err = nil; want open-failure error")
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("err = %v; want fs.ErrNotExist", err)
	}
}

// TestWalkerSatisfiesInterface confirms the compile-time assertion in
// walker.go holds (caught at compile time, but explicit for the
// PHASE_4.md § 6 DoD).
func TestWalkerSatisfiesInterface(t *testing.T) {
	var iface interface {
		WalkRoot(context.Context, model.WalkOptions, model.RootSpec, chan<- model.ReducerInput) error
	} = NewWalker()
	_ = iface
}

// fileNameForIdx returns a deterministic short name from an integer.
// Avoids collisions and keeps names sorted lexically.
func fileNameForIdx(i int) string {
	const digits = "0123456789abcdefghijklmnopqrstuvwxyz"
	if i < len(digits) {
		return string(digits[i])
	}
	b := []byte{digits[i/len(digits)%len(digits)], digits[i%len(digits)]}
	if i >= len(digits)*len(digits) {
		b = append([]byte{digits[i/(len(digits)*len(digits))]}, b...)
	}
	return string(b)
}

// Sanity: unix.Mkfifo exists. (Test uses Mkfifo in fixture creation
// elsewhere; this verifies linkage on the build host.)
func TestUnixMkfifoLinks(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "f")
	if err := unix.Mkfifo(fifo, 0o644); err != nil {
		t.Fatalf("unix.Mkfifo: %v", err)
	}
}
