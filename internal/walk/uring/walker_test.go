//go:build linux && uring

package uring

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"go.uber.org/goleak"
	"golang.org/x/sys/unix"

	"github.com/jafo/dude/internal/iouring"
	"github.com/jafo/dude/internal/model"
	"github.com/jafo/dude/internal/walk/lxshared"
)

// rootSpecForDir builds a model.RootSpec for a directory.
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

func drainSink(sink <-chan model.ReducerInput) []model.DirBatch {
	var out []model.DirBatch
	for v := range sink {
		if b, ok := v.(model.DirBatch); ok {
			out = append(out, b)
		}
	}
	return out
}

func findFinalBatch(batches []model.DirBatch, path string) *model.DirBatch {
	for i := range batches {
		if !batches[i].Continued && batches[i].DirPath == path {
			return &batches[i]
		}
	}
	return nil
}

// nullFallback is a stub walk.Walker for tests that don't exercise
// the fallback path. NewWalker(nullFallback{}) avoids needing the
// linux walker as a dep here.
type nullFallback struct{}

func (nullFallback) WalkRoot(context.Context, model.WalkOptions, model.RootSpec, chan<- model.ReducerInput) error {
	return errors.New("nullFallback: WalkRoot called unexpectedly")
}
func (nullFallback) SetPermReporter(func(string))          {}
func (nullFallback) SetVerboseLogger(func(string, error))  {}
func (nullFallback) SetBrokenSymlinkReporter(func(string)) {}
func (nullFallback) SetCycleReporter(func(string))         {}

// requireProbeOrSkip skips the test if io_uring + IORING_OP_STATX
// aren't available on this host.
func requireProbeOrSkip(t *testing.T) {
	t.Helper()
	if !iouring.Probe() {
		t.Skip("io_uring + IORING_OP_STATX not available on this host")
	}
}

// TestWalker_SingleFile: one regular file; one final DirBatch.
func TestWalker_SingleFile(t *testing.T) {
	requireProbeOrSkip(t)
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("hello"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	w := NewWalker(nullFallback{})
	sink := make(chan model.ReducerInput, 16)
	done := make(chan []model.DirBatch, 1)
	go func() { done <- drainSink(sink) }()
	if err := w.WalkRoot(context.Background(), model.WalkOptions{Workers: 1}, rootSpecForDir(t, dir), sink); err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}
	close(sink)
	batches := <-done

	b := findFinalBatch(batches, dir)
	if b == nil {
		t.Fatal("no final batch for root")
	}
	if len(b.Entries) != 1 || b.Entries[0].Name != "f" {
		t.Fatalf("entries = %+v; want one named f", b.Entries)
	}
	if b.Entries[0].Kind != model.KindFile {
		t.Errorf("Kind = %v; want File", b.Entries[0].Kind)
	}
}

// TestWalker_NestedDirs: root with one subdir holding one file.
func TestWalker_NestedDirs(t *testing.T) {
	requireProbeOrSkip(t)
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sub, "f"), []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	w := NewWalker(nullFallback{})
	sink := make(chan model.ReducerInput, 16)
	done := make(chan []model.DirBatch, 1)
	go func() { done <- drainSink(sink) }()
	if err := w.WalkRoot(context.Background(), model.WalkOptions{Workers: 1}, rootSpecForDir(t, dir), sink); err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}
	close(sink)
	batches := <-done

	root := findFinalBatch(batches, dir)
	if root == nil || root.SubdirCount != 1 || len(root.Entries) != 0 {
		t.Fatalf("root batch wrong: %+v", root)
	}
	subB := findFinalBatch(batches, sub)
	if subB == nil || len(subB.Entries) != 1 || subB.Entries[0].Name != "f" {
		t.Fatalf("sub batch wrong: %+v", subB)
	}
}

// TestWalker_FanoutBatching: a dir with 1000 files exercises multiple
// statx batches per processJob (ceil(1000/256) = 4 batch rounds).
func TestWalker_FanoutBatching(t *testing.T) {
	requireProbeOrSkip(t)
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	for i := 0; i < 1000; i++ {
		if err := os.WriteFile(filepath.Join(dir, "f"+strings.Repeat("a", i%10)+strings.Repeat("b", i/10)), []byte("x"), 0o644); err != nil {
			t.Fatalf("WriteFile %d: %v", i, err)
		}
	}

	w := NewWalker(nullFallback{})
	sink := make(chan model.ReducerInput, 32)
	done := make(chan []model.DirBatch, 1)
	go func() { done <- drainSink(sink) }()
	if err := w.WalkRoot(context.Background(), model.WalkOptions{Workers: 1}, rootSpecForDir(t, dir), sink); err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}
	close(sink)
	batches := <-done

	// Combine the Continued + final batches for the root.
	var total int
	for _, b := range batches {
		if b.DirPath == dir {
			total += len(b.Entries)
		}
	}
	if total != 1000 {
		t.Fatalf("total entries = %d; want 1000", total)
	}
}

// TestWalker_EmptyDir: emits one batch with no entries.
func TestWalker_EmptyDir(t *testing.T) {
	requireProbeOrSkip(t)
	defer goleak.VerifyNone(t)
	dir := t.TempDir()

	w := NewWalker(nullFallback{})
	sink := make(chan model.ReducerInput, 16)
	done := make(chan []model.DirBatch, 1)
	go func() { done <- drainSink(sink) }()
	if err := w.WalkRoot(context.Background(), model.WalkOptions{Workers: 1}, rootSpecForDir(t, dir), sink); err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}
	close(sink)
	batches := <-done

	b := findFinalBatch(batches, dir)
	if b == nil || len(b.Entries) != 0 || b.SubdirCount != 0 {
		t.Fatalf("empty-dir batch wrong: %+v", b)
	}
}

// TestWalker_PermDenied: chmod-0 subdir → PermDenied++, ErrUnreadable.
func TestWalker_PermDenied(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod 0 does not deny access to root")
	}
	requireProbeOrSkip(t)
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	bad := filepath.Join(dir, "noaccess")
	if err := os.Mkdir(bad, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if err := os.Chmod(bad, 0); err != nil {
		t.Fatalf("Chmod 0: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(bad, 0o755) })

	var permCalls atomic.Int64
	w := NewWalker(nullFallback{})
	w.SetPermReporter(func(string) { permCalls.Add(1) })

	sink := make(chan model.ReducerInput, 16)
	done := make(chan []model.DirBatch, 1)
	go func() { done <- drainSink(sink) }()
	if err := w.WalkRoot(context.Background(), model.WalkOptions{Workers: 1}, rootSpecForDir(t, dir), sink); err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}
	close(sink)
	batches := <-done

	b := findFinalBatch(batches, bad)
	if b == nil {
		t.Fatal("no batch for unreadable subdir")
	}
	if !b.ErrUnreadable || b.Errs.PermDenied != 1 {
		t.Errorf("bad batch: %+v", b)
	}
	if permCalls.Load() != 1 {
		t.Errorf("perm callback called %d times; want 1", permCalls.Load())
	}
}

// TestWalker_RootEnoent: root path doesn't exist → c.SetRootError;
// WalkRoot returns the wrapped error.
func TestWalker_RootEnoent(t *testing.T) {
	requireProbeOrSkip(t)
	defer goleak.VerifyNone(t)
	rs := model.RootSpec{
		Path:   "/nonexistent-walker-uring-test-path",
		Idx:    0,
		Kind:   model.KindDir,
		Dev:    1,
		Ino:    1,
		Blocks: 0,
		Size:   0,
	}

	w := NewWalker(nullFallback{})
	sink := make(chan model.ReducerInput, 16)
	done := make(chan []model.DirBatch, 1)
	go func() { done <- drainSink(sink) }()
	walkErr := w.WalkRoot(context.Background(), model.WalkOptions{Workers: 1}, rs, sink)
	close(sink)
	<-done

	if walkErr == nil {
		t.Fatal("WalkRoot returned nil for nonexistent root; want wrapped error")
	}
	if !strings.Contains(walkErr.Error(), "open") {
		t.Errorf("err = %v; want wrapped open error", walkErr)
	}
}

// fallbackRecorder is a fake walker that records its WalkRoot call.
type fallbackRecorder struct {
	called atomic.Int64
}

func (f *fallbackRecorder) WalkRoot(ctx context.Context, opts model.WalkOptions, root model.RootSpec, sink chan<- model.ReducerInput) error {
	f.called.Add(1)
	// Emit one empty batch so the reducer / drain doesn't hang.
	sink <- model.DirBatch{
		DirPath:     root.Path,
		Depth:       0,
		RootIdx:     root.Idx,
		Continued:   false,
		SubdirCount: 0,
	}
	return nil
}
func (f *fallbackRecorder) SetPermReporter(func(string))          {}
func (f *fallbackRecorder) SetVerboseLogger(func(string, error))  {}
func (f *fallbackRecorder) SetBrokenSymlinkReporter(func(string)) {}
func (f *fallbackRecorder) SetCycleReporter(func(string))         {}

// TestWalker_FallbackOnProbeFail: when probeFn returns false the
// walker delegates to the fallback walker. verbose logger fires
// exactly once with the "io_uring unavailable" message.
func TestWalker_FallbackOnProbeFail(t *testing.T) {
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// Inject probe-fail.
	orig := probeFn
	t.Cleanup(func() { probeFn = orig })
	probeFn = func() bool { return false }

	fb := &fallbackRecorder{}
	w := NewWalker(fb)
	var verboseCalls atomic.Int64
	var verboseErr atomic.Value
	w.SetVerboseLogger(func(path string, err error) {
		verboseCalls.Add(1)
		verboseErr.Store(err.Error())
	})

	sink := make(chan model.ReducerInput, 16)
	done := make(chan []model.DirBatch, 1)
	go func() { done <- drainSink(sink) }()
	if err := w.WalkRoot(context.Background(), model.WalkOptions{Workers: 1}, rootSpecForDir(t, dir), sink); err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}
	close(sink)
	<-done

	if fb.called.Load() != 1 {
		t.Errorf("fallback called %d times; want 1", fb.called.Load())
	}
	if verboseCalls.Load() != 1 {
		t.Errorf("verbose calls = %d; want 1", verboseCalls.Load())
	}
	if v, ok := verboseErr.Load().(string); !ok || !strings.Contains(v, "io_uring unavailable") {
		t.Errorf("verbose err = %v; want 'io_uring unavailable' message", v)
	}
}

// TestWalker_PerCqeStatxMaskValidation: when ValidateStatxMask
// returns ErrStatxIncomplete for an entry, the walker routes it
// through classifyMetadataErr → Other++ and excludes it from the
// batch. Phase 5 M2 codex finding #3 regression test.
//
// Implementation: we swap readDirentsFn with a stub that returns a
// REAL kernel dirent buffer, then count the entries in the final
// batch and assert that the mask-cleared one is missing. To trigger
// the validation failure we need to manipulate the kernel's statx
// response — easier via a higher-level seam.
//
// For now, we exercise the validation path via lxshared.ValidateStatxMask
// directly + classifyMetadataErr; the full integration goes through
// lxshared.StatxMask which is the kernel's contract. So this is a
// unit test on the validation path itself.
func TestWalker_PerCqeStatxMaskValidation(t *testing.T) {
	// Direct unit test of ValidateStatxMask + Walker.classifyMetadataErr
	// composition.
	sx := &unix.Statx_t{Mask: lxshared.RequiredStatxFields &^ unix.STATX_BLOCKS}
	if err := lxshared.ValidateStatxMask(sx); err == nil {
		t.Fatal("ValidateStatxMask returned nil for incomplete mask; want ErrStatxIncomplete")
	}
	w := NewWalker(nullFallback{})
	var verboseCalls atomic.Int64
	w.SetVerboseLogger(func(string, error) { verboseCalls.Add(1) })
	var errs model.ErrCounts
	w.classifyMetadataErr("/whatever", lxshared.ErrStatxIncomplete, &errs)
	if errs.Other != 1 {
		t.Errorf("Other = %d; want 1", errs.Other)
	}
	if verboseCalls.Load() != 1 {
		t.Errorf("verbose calls = %d; want 1", verboseCalls.Load())
	}
}

// TestWalker_Cancellation: SIGINT mid-walk → workers exit cleanly;
// goleak-clean. Uses a deeply-nested fixture so the walk takes long
// enough to cancel between batches.
func TestWalker_Cancellation(t *testing.T) {
	requireProbeOrSkip(t)
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	// Build a 3-deep tree with 100 files per level.
	for i := 0; i < 3; i++ {
		for j := 0; j < 100; j++ {
			path := filepath.Join(dir, strings.Repeat("d/", i)+strings.Repeat("a", j+1))
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	w := NewWalker(nullFallback{})
	sink := make(chan model.ReducerInput, 1024)
	done := make(chan []model.DirBatch, 1)
	go func() { done <- drainSink(sink) }()

	walkDone := make(chan error, 1)
	go func() {
		walkDone <- w.WalkRoot(ctx, model.WalkOptions{Workers: 2}, rootSpecForDir(t, dir), sink)
	}()
	// Cancel quickly.
	cancel()
	err := <-walkDone
	close(sink)
	<-done
	// context.Canceled is acceptable; nil is also acceptable (the
	// walk happened to complete before cancellation propagated).
	// Any OTHER error is unexpected.
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("WalkRoot: unexpected error %v (want nil or context.Canceled)", err)
	}
}

// TestWalker_OverlongNameRejected: a kernel-emitted dirent with
// Name > NAME_MAX is rejected as malformed instead of silently
// truncating. Codex M3 finding #3 regression test. Uses the
// readDirentsFn seam to inject a synthetic dirent with a 300-char
// name.
func TestWalker_OverlongNameRejected(t *testing.T) {
	requireProbeOrSkip(t)
	defer goleak.VerifyNone(t)
	dir := t.TempDir()

	// Build a 300-byte name (> NAME_MAX=255).
	longName := strings.Repeat("a", 300)
	origRead := readDirentsFn
	t.Cleanup(func() { readDirentsFn = origRead })
	calls := atomic.Int64{}
	readDirentsFn = func(walkCtx context.Context, fd int, buf []byte) (int, error) {
		n := calls.Add(1)
		if n > 1 {
			return 0, io.EOF
		}
		// Synthesize a single dirent with a 300-char name. reclen
		// = prefix(19) + 300 + 1 (null) rounded up to multiple of 8.
		nameBytes := []byte(longName)
		raw := lxshared.DirentPrefixSize + len(nameBytes) + 1
		reclen := (raw + 7) &^ 7
		writeU64NE(buf[0:8], 1)  // ino
		writeU64NE(buf[8:16], 0) // off
		writeU16NE(buf[16:18], uint16(reclen))
		buf[18] = unix.DT_REG
		copy(buf[19:], nameBytes)
		buf[19+len(nameBytes)] = 0
		return reclen, nil
	}

	var verboseCalls atomic.Int64
	w := NewWalker(nullFallback{})
	w.SetVerboseLogger(func(string, error) { verboseCalls.Add(1) })

	sink := make(chan model.ReducerInput, 16)
	done := make(chan []model.DirBatch, 1)
	go func() { done <- drainSink(sink) }()
	walkErr := w.WalkRoot(context.Background(), model.WalkOptions{Workers: 1}, rootSpecForDir(t, dir), sink)
	close(sink)
	<-done
	// Root readdir error → root-fatal. (The single-record buffer
	// fires on root, so we get a RootError, not a per-job batch.)
	if walkErr == nil {
		t.Fatal("WalkRoot: want non-nil error from overlong-name malformed dirent")
	}
	if !strings.Contains(walkErr.Error(), "NAME_MAX") {
		t.Errorf("err = %v; want NAME_MAX-related wrapped error", walkErr)
	}
}

// writeU64NE / writeU16NE: small native-endian writers for the
// overlong-name test. Lifted from lxshared/dirent_test.go's
// makeDirent — kept inline here to avoid exporting more from
// lxshared just for tests.
func writeU64NE(b []byte, v uint64) {
	// LittleEndian on amd64/arm64; both are NE on these platforms.
	b[0] = byte(v)
	b[1] = byte(v >> 8)
	b[2] = byte(v >> 16)
	b[3] = byte(v >> 24)
	b[4] = byte(v >> 32)
	b[5] = byte(v >> 40)
	b[6] = byte(v >> 48)
	b[7] = byte(v >> 56)
}
func writeU16NE(b []byte, v uint16) {
	b[0] = byte(v)
	b[1] = byte(v >> 8)
}

// io.EOF / _ unused-import shields for goimports.
var _ = io.EOF
