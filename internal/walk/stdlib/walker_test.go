//go:build linux

// The walker_test.go fixtures build *syscall.Stat_t directly to inject Dev /
// Ino / Nlink / Blocks. Those struct field types diverge across unix
// variants (Linux uses uint64, Darwin uses int32/uint16) so the injected-
// error fixtures are Linux-only. Phase 1's primary target is Linux per
// SPEC § 1; CI runs full tests only on Linux.

package stdlib

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/jafo/dude/internal/model"
)

// fakeDev / fakeNlink convert from the portable uint64/uint32 forms used in
// the test fixtures to the syscall.Stat_t field types. On Linux both are
// uint64; the conversion is a no-op (for Dev) or a widening cast (for
// Nlink). The Darwin variant would need different conversions, which is
// why the test file is //go:build linux.
func fakeDev(d uint64) uint64   { return d }
func fakeNlink(n uint32) uint64 { return uint64(n) }

// drainSink reads all batches sent to sink into a slice. Returns once the
// channel is closed.
func drainSink(t *testing.T, sink chan model.ReducerInput) []model.DirBatch {
	t.Helper()
	var out []model.DirBatch
	for ri := range sink {
		b, ok := ri.(model.DirBatch)
		if !ok {
			t.Fatalf("non-DirBatch on sink: %T", ri)
		}
		out = append(out, b)
	}
	return out
}

// runWalk runs WalkRoot to completion with a background drainer goroutine,
// waits for the drainer to finish, and returns the collected batches plus
// the WalkRoot return error. Safe for use as `batches, err := runWalk(...)`
// — the drainer is fully reaped before this returns, so reading batches is
// race-free.
func runWalk(t *testing.T, w *Walker, ctx context.Context, opts model.WalkOptions, root model.RootSpec) ([]model.DirBatch, error) {
	t.Helper()
	sink := make(chan model.ReducerInput, 64)
	done := make(chan struct{})
	var batches []model.DirBatch
	go func() {
		defer close(done)
		batches = drainSink(t, sink)
	}()
	err := w.WalkRoot(ctx, opts, root, sink)
	close(sink)
	<-done
	return batches, err
}

// statForRoot stats the on-disk path and returns a RootSpec. Blocks is
// returned in BYTES (raw st_blocks × 512), matching the RootSpec.Blocks
// contract in types.go / SPEC § 6.3.
func statForRoot(t *testing.T, root string, idx int) model.RootSpec {
	t.Helper()
	fi, err := os.Lstat(root)
	if err != nil {
		t.Fatalf("lstat %s: %v", root, err)
	}
	dev, ino, _, rawBlocks, _ := statInfo(fi)
	kind := classifyKind(fi)
	return model.RootSpec{
		Path:   root,
		Idx:    idx,
		Dev:    dev,
		Ino:    ino,
		Blocks: rawBlocks * 512,
		Size:   fi.Size(),
		Kind:   kind,
	}
}

// ---------------------------------------------------------------------------
// FS-real tests. These exercise the production osDirSource via real syscalls.
// Skipped under uid=0 where chmod-0 can't reproduce EACCES.
// ---------------------------------------------------------------------------

func TestWalkerOrdinaryTree(t *testing.T) {
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	// /dir/a (regular file)
	// /dir/b (regular file)
	// /dir/sub/c
	mustWriteFile(t, filepath.Join(dir, "a"), []byte("hello"))
	mustWriteFile(t, filepath.Join(dir, "b"), []byte("world"))
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(dir, "sub", "c"), []byte("xyzzy"))

	root := statForRoot(t, dir, 0)
	w := NewWalker()
	sink := make(chan model.ReducerInput, 16)
	ctx := context.Background()

	var batches []model.DirBatch
	done := make(chan struct{})
	go func() {
		batches = drainSink(t, sink)
		close(done)
	}()

	if err := w.WalkRoot(ctx, model.WalkOptions{Workers: 2}, root, sink); err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}
	close(sink)
	<-done

	// We expect 2 batches (one per directory walked): root with 2 entries +
	// 1 subdir, sub with 1 entry + 0 subdirs.
	if len(batches) != 2 {
		t.Fatalf("got %d batches, want 2: %#v", len(batches), batches)
	}
	// Find root and sub batches.
	var rootBatch, subBatch *model.DirBatch
	for i := range batches {
		switch batches[i].DirPath {
		case dir:
			rootBatch = &batches[i]
		case filepath.Join(dir, "sub"):
			subBatch = &batches[i]
		}
	}
	if rootBatch == nil || subBatch == nil {
		t.Fatalf("missing root or sub batch; got %+v", batches)
	}
	if rootBatch.SubdirCount != 1 {
		t.Errorf("root SubdirCount = %d; want 1", rootBatch.SubdirCount)
	}
	if len(rootBatch.Entries) != 2 {
		t.Errorf("root has %d entries; want 2 (a, b)", len(rootBatch.Entries))
	}
	if subBatch.SubdirCount != 0 {
		t.Errorf("sub SubdirCount = %d; want 0", subBatch.SubdirCount)
	}
	if len(subBatch.Entries) != 1 {
		t.Errorf("sub has %d entries; want 1 (c)", len(subBatch.Entries))
	}
	if rootBatch.Continued || subBatch.Continued {
		t.Errorf("Continued should be false on terminal batches")
	}
}

func TestWalkerEmptyTree(t *testing.T) {
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	root := statForRoot(t, dir, 0)

	w := NewWalker()
	sink := make(chan model.ReducerInput, 4)
	ctx := context.Background()

	var batches []model.DirBatch
	done := make(chan struct{})
	go func() {
		batches = drainSink(t, sink)
		close(done)
	}()

	if err := w.WalkRoot(ctx, model.WalkOptions{Workers: 1}, root, sink); err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}
	close(sink)
	<-done

	if len(batches) != 1 {
		t.Fatalf("want 1 batch; got %d", len(batches))
	}
	b := batches[0]
	if b.DirPath != dir {
		t.Errorf("DirPath = %s; want %s", b.DirPath, dir)
	}
	if len(b.Entries) != 0 || b.SubdirCount != 0 {
		t.Errorf("empty-dir batch has Entries=%d Subdir=%d; want both 0", len(b.Entries), b.SubdirCount)
	}
	if b.Continued {
		t.Errorf("empty-dir batch should be Continued=false")
	}
}

func TestWalkerExact4096Dir(t *testing.T) {
	defer goleak.VerifyNone(t)
	dir := t.TempDir()
	// Create exactly 4096 regular files.
	for i := 0; i < 4096; i++ {
		mustWriteFile(t, filepath.Join(dir, "f"+itoa(i)), nil)
	}
	root := statForRoot(t, dir, 0)

	w := NewWalker()
	sink := make(chan model.ReducerInput, 4)
	ctx := context.Background()

	var batches []model.DirBatch
	done := make(chan struct{})
	go func() {
		batches = drainSink(t, sink)
		close(done)
	}()

	if err := w.WalkRoot(ctx, model.WalkOptions{Workers: 1}, root, sink); err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}
	close(sink)
	<-done

	// Expect: one Continued:true with 4096 entries, then one Continued:false
	// with 0 entries (the tail of an exact-4096 enumeration).
	if len(batches) != 2 {
		t.Fatalf("want 2 batches for exact-4096 dir; got %d", len(batches))
	}
	if !batches[0].Continued || len(batches[0].Entries) != 4096 {
		t.Errorf("first batch: Continued=%v Entries=%d; want true,4096", batches[0].Continued, len(batches[0].Entries))
	}
	if batches[1].Continued || len(batches[1].Entries) != 0 {
		t.Errorf("final batch: Continued=%v Entries=%d; want false,0", batches[1].Continued, len(batches[1].Entries))
	}
}

func TestWalkerChmod0SubdirEACCES(t *testing.T) {
	defer goleak.VerifyNone(t)
	if os.Geteuid() == 0 {
		t.Skip("running as root; chmod 0 doesn't restrict access")
	}
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "ok"), []byte("ok"))
	sub := filepath.Join(dir, "denied")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(sub, "hidden"), []byte("hidden"))
	// Make denied unreadable; restore on cleanup.
	if err := os.Chmod(sub, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(sub, 0o755) })

	var permCalls []string
	w := NewWalker()
	w.SetPermReporter(func(p string) { permCalls = append(permCalls, p) })

	root := statForRoot(t, dir, 0)
	sink := make(chan model.ReducerInput, 8)
	ctx := context.Background()

	var batches []model.DirBatch
	done := make(chan struct{})
	go func() {
		batches = drainSink(t, sink)
		close(done)
	}()

	if err := w.WalkRoot(ctx, model.WalkOptions{Workers: 1}, root, sink); err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}
	close(sink)
	<-done

	// Two batches: root (which lists `denied` as a subdir + `ok` as a file)
	// and `denied` itself (with ErrUnreadable + PermDenied=1).
	if len(batches) != 2 {
		t.Fatalf("want 2 batches; got %d: %+v", len(batches), batches)
	}
	var deniedBatch *model.DirBatch
	for i := range batches {
		if batches[i].DirPath == sub {
			deniedBatch = &batches[i]
		}
	}
	if deniedBatch == nil {
		t.Fatalf("missing denied-subdir batch: %+v", batches)
	}
	if !deniedBatch.ErrUnreadable {
		t.Errorf("denied batch ErrUnreadable=false; want true")
	}
	if deniedBatch.Errs.PermDenied != 1 {
		t.Errorf("denied batch PermDenied=%d; want 1", deniedBatch.Errs.PermDenied)
	}
	if len(permCalls) != 1 || permCalls[0] != sub {
		t.Errorf("perm reporter called %v; want exactly [%s]", permCalls, sub)
	}
}

func TestWalkerRootOpenENOENT(t *testing.T) {
	defer goleak.VerifyNone(t)
	bogus := filepath.Join(t.TempDir(), "does-not-exist")
	root := model.RootSpec{Path: bogus, Idx: 0, Kind: model.KindDir}
	w := NewWalker()
	sink := make(chan model.ReducerInput, 4)

	// Drain in the background.
	go func() {
		for range sink {
		}
	}()

	err := w.WalkRoot(context.Background(), model.WalkOptions{Workers: 1}, root, sink)
	if err == nil {
		t.Fatalf("WalkRoot returned nil; want a wrapped ENOENT")
	}
	if !errors.Is(err, syscall.ENOENT) && !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("WalkRoot error = %v; want ENOENT-ish", err)
	}
	close(sink)
}

// ---------------------------------------------------------------------------
// Injected-error tests via dirSource fake. These pin the error-classification
// matrix that the FS-real layer can't reliably reproduce.
// ---------------------------------------------------------------------------

// fakeFS is a deterministic dirSource: each path's open and readdir behavior
// is scripted via maps. Single-shot stuff is fine — only one job runs per
// test in these unit tests.
type fakeFS struct {
	openErr      map[string]error // path → error to return from Open()
	dirContents  map[string][]fakeEntry
	dirReadErr   map[string]error // mid-readdir error (returned after the chunk that triggers it)
	dirReadErrAt map[string]int   // entry index (0-based) at which to return dirReadErr; 0 = first call returns 0 entries + err; N = entry N's batch ends with err
	lstatFor     map[string]fs.FileInfo
	lstatErr     map[string]error
	statFor      map[string]fs.FileInfo // Phase 2: -L target resolution
	statErr      map[string]error
}

type fakeEntry struct {
	name string
	mode fs.FileMode
}

func (f *fakeFS) Open(path string) (dirHandle, error) {
	if err, ok := f.openErr[path]; ok {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	entries, ok := f.dirContents[path]
	if !ok {
		return nil, &os.PathError{Op: "open", Path: path, Err: syscall.ENOENT}
	}
	return &fakeHandle{
		entries:  entries,
		midErr:   f.dirReadErr[path],
		midErrAt: f.dirReadErrAt[path],
	}, nil
}

func (f *fakeFS) Lstat(path string) (fs.FileInfo, error) {
	if err, ok := f.lstatErr[path]; ok {
		return nil, &os.PathError{Op: "lstat", Path: path, Err: err}
	}
	if fi, ok := f.lstatFor[path]; ok {
		return fi, nil
	}
	return nil, &os.PathError{Op: "lstat", Path: path, Err: syscall.ENOENT}
}

func (f *fakeFS) Stat(path string) (fs.FileInfo, error) {
	if err, ok := f.statErr[path]; ok {
		return nil, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if fi, ok := f.statFor[path]; ok {
		return fi, nil
	}
	return nil, &os.PathError{Op: "stat", Path: path, Err: syscall.ENOENT}
}

type fakeHandle struct {
	entries  []fakeEntry
	cursor   int
	midErr   error
	midErrAt int // entry index at which the next ReadDir call yields midErr (after returning entries up to it)
}

func (h *fakeHandle) ReadDir(n int) ([]os.DirEntry, error) {
	// Past the end: either fire a post-EOF injected error (one shot) or
	// return io.EOF.
	if h.cursor >= len(h.entries) {
		if h.midErr != nil && h.midErrAt >= len(h.entries) {
			err := h.midErr
			h.midErr = nil
			return nil, err
		}
		return nil, io.EOF
	}
	end := h.cursor + n
	if end > len(h.entries) {
		end = len(h.entries)
	}
	// Injected error mid-chunk: truncate the chunk and return the error
	// (one shot).
	if h.midErr != nil && h.midErrAt >= h.cursor && h.midErrAt < end {
		out := make([]os.DirEntry, 0, h.midErrAt-h.cursor)
		for i := h.cursor; i < h.midErrAt; i++ {
			out = append(out, &fakeDirEntry{e: h.entries[i]})
		}
		h.cursor = h.midErrAt
		err := h.midErr
		h.midErr = nil
		return out, err
	}
	// Normal chunk.
	out := make([]os.DirEntry, 0, end-h.cursor)
	for i := h.cursor; i < end; i++ {
		out = append(out, &fakeDirEntry{e: h.entries[i]})
	}
	h.cursor = end
	// If we just hit the natural end and a post-EOF error is queued, fire
	// it alongside the chunk (matches Go's ReadDir semantics: non-empty
	// chunk + io.EOF together is allowed; substituting EIO for EOF here is
	// the closest analog).
	if end == len(h.entries) {
		if h.midErr != nil && h.midErrAt >= len(h.entries) {
			err := h.midErr
			h.midErr = nil
			return out, err
		}
		return out, io.EOF
	}
	return out, nil
}

func (h *fakeHandle) Close() error { return nil }

type fakeDirEntry struct{ e fakeEntry }

func (d *fakeDirEntry) Name() string               { return d.e.name }
func (d *fakeDirEntry) IsDir() bool                { return d.e.mode.IsDir() }
func (d *fakeDirEntry) Type() fs.FileMode          { return d.e.mode.Type() }
func (d *fakeDirEntry) Info() (fs.FileInfo, error) { return nil, errors.New("not implemented") }

// fakeFileInfo lets us hand a synthetic *syscall.Stat_t to statInfo.
type fakeFileInfo struct {
	name    string
	size    int64
	mode    fs.FileMode
	statSys *syscall.Stat_t
}

func (f *fakeFileInfo) Name() string       { return f.name }
func (f *fakeFileInfo) Size() int64        { return f.size }
func (f *fakeFileInfo) Mode() fs.FileMode  { return f.mode }
func (f *fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f *fakeFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f *fakeFileInfo) Sys() any           { return f.statSys }

// makeFakeFile builds a fakeFileInfo for a regular file with given blocks/size.
func makeFakeFile(name string, size, blocks int64, dev, ino uint64) *fakeFileInfo {
	return &fakeFileInfo{
		name: name,
		size: size,
		mode: 0o644,
		statSys: &syscall.Stat_t{
			Dev:    fakeDev(dev),
			Ino:    ino,
			Nlink:  fakeNlink(1),
			Blocks: blocks,
		},
	}
}

func TestWalkerInjected_OpenEACCESNonRoot(t *testing.T) {
	defer goleak.VerifyNone(t)
	// Root opens fine and lists one subdir "denied". Open(/denied) returns
	// EACCES; expect a final batch with ErrUnreadable + PermDenied=1 and
	// the perm reporter called.
	parent := "/parent"
	sub := "/parent/denied"
	subFI := &fakeFileInfo{
		name: "denied",
		mode: fs.ModeDir, // chmod-0 simulated by openErr below; permissions on the FileInfo are irrelevant
		statSys: &syscall.Stat_t{
			Dev: fakeDev(1), Ino: 100, Nlink: fakeNlink(2), Blocks: 8,
		},
	}
	f := &fakeFS{
		openErr: map[string]error{sub: syscall.EACCES},
		dirContents: map[string][]fakeEntry{
			parent: {{name: "denied", mode: fs.ModeDir}},
		},
		lstatFor: map[string]fs.FileInfo{
			sub: subFI,
		},
	}
	var permCalls []string
	w := newWalkerWithSource(f)
	w.SetPermReporter(func(p string) { permCalls = append(permCalls, p) })

	root := model.RootSpec{
		Path:   parent,
		Idx:    0,
		Dev:    1,
		Ino:    1,
		Blocks: 8 * 512,
		Size:   4096,
		Kind:   model.KindDir,
	}
	batches, err := runWalk(t, w, context.Background(), model.WalkOptions{Workers: 1}, root)
	if err != nil {
		t.Fatalf("WalkRoot: %v", err)
	}

	// Expect two batches: parent (Continued:false, 0 entries, 1 subdir) and
	// denied (Continued:false, 0 entries, ErrUnreadable:true, PermDenied=1).
	if len(batches) != 2 {
		t.Fatalf("got %d batches; want 2", len(batches))
	}
	var deniedBatch *model.DirBatch
	for i := range batches {
		if batches[i].DirPath == sub {
			deniedBatch = &batches[i]
		}
	}
	if deniedBatch == nil {
		t.Fatal("missing denied batch")
	}
	if !deniedBatch.ErrUnreadable {
		t.Errorf("denied ErrUnreadable=false; want true")
	}
	if deniedBatch.Errs.PermDenied != 1 {
		t.Errorf("denied PermDenied=%d; want 1", deniedBatch.Errs.PermDenied)
	}
	// Pre-stat'd dir self-bytes should be carried forward (blocks*512 = 8*512 = 4096).
	if deniedBatch.DirBytes != 8*512 {
		t.Errorf("denied DirBytes=%d; want %d", deniedBatch.DirBytes, 8*512)
	}
	if len(permCalls) != 1 {
		t.Errorf("perm reporter called %d times; want 1", len(permCalls))
	}
}

// TestWalkerVerboseLoggerCalledForNonPerm: the verbose logger fires for
// ENOENT and Other errors (PHASE_1.md § 4.10 / SPEC § 6.9 --verbose
// contract). EACCES uses the perm sentinel path, not the verbose logger.
func TestWalkerVerboseLoggerCalledForNonPerm(t *testing.T) {
	defer goleak.VerifyNone(t)
	parent := "/parent"
	vanished := "/parent/vanished"
	other := "/parent/other"
	f := &fakeFS{
		openErr: map[string]error{
			vanished: syscall.ENOENT,
			other:    syscall.EIO,
		},
		dirContents: map[string][]fakeEntry{
			parent: {
				{name: "vanished", mode: fs.ModeDir},
				{name: "other", mode: fs.ModeDir},
			},
		},
		lstatFor: map[string]fs.FileInfo{
			vanished: &fakeFileInfo{name: "vanished", mode: fs.ModeDir | 0o755,
				statSys: &syscall.Stat_t{Dev: fakeDev(1), Ino: 100, Nlink: fakeNlink(2), Blocks: 8}},
			other: &fakeFileInfo{name: "other", mode: fs.ModeDir | 0o755,
				statSys: &syscall.Stat_t{Dev: fakeDev(1), Ino: 101, Nlink: fakeNlink(2), Blocks: 8}},
		},
	}
	var verboseCalls []string
	w := newWalkerWithSource(f)
	w.SetVerboseLogger(func(path string, _ error) { verboseCalls = append(verboseCalls, path) })

	root := model.RootSpec{Path: parent, Idx: 0, Dev: 1, Ino: 1, Blocks: 8 * 512, Kind: model.KindDir}
	_, err := runWalk(t, w, context.Background(), model.WalkOptions{Workers: 1}, root)
	if err != nil {
		t.Fatal(err)
	}
	if len(verboseCalls) != 2 {
		t.Fatalf("verbose logger called %d times; want 2 (ENOENT + EIO)", len(verboseCalls))
	}
}

func TestWalkerInjected_OpenENOENTNonRoot(t *testing.T) {
	defer goleak.VerifyNone(t)
	parent := "/parent"
	sub := "/parent/vanished"
	subFI := &fakeFileInfo{
		name: "vanished",
		mode: fs.ModeDir | 0o755,
		statSys: &syscall.Stat_t{
			Dev: fakeDev(1), Ino: 100, Nlink: fakeNlink(2), Blocks: 8,
		},
	}
	f := &fakeFS{
		openErr: map[string]error{sub: syscall.ENOENT},
		dirContents: map[string][]fakeEntry{
			parent: {{name: "vanished", mode: fs.ModeDir}},
		},
		lstatFor: map[string]fs.FileInfo{sub: subFI},
	}
	w := newWalkerWithSource(f)
	root := model.RootSpec{Path: parent, Idx: 0, Dev: 1, Ino: 1, Blocks: 8 * 512, Kind: model.KindDir}
	batches, err := runWalk(t, w, context.Background(), model.WalkOptions{Workers: 1}, root)
	if err != nil {
		t.Fatal(err)
	}
	var van *model.DirBatch
	for i := range batches {
		if batches[i].DirPath == sub {
			van = &batches[i]
		}
	}
	if van == nil {
		t.Fatal("missing vanished batch")
	}
	if van.ErrUnreadable {
		t.Errorf("ENOENT must not set ErrUnreadable")
	}
	if van.Errs.NotFound != 1 || van.Errs.PermDenied != 0 {
		t.Errorf("ENOENT classified as %+v; want NotFound=1", van.Errs)
	}
}

func TestWalkerInjected_OpenENOENTRootFatal(t *testing.T) {
	defer goleak.VerifyNone(t)
	root := "/missing"
	f := &fakeFS{openErr: map[string]error{root: syscall.ENOENT}}
	w := newWalkerWithSource(f)
	_, err := runWalk(t, w, context.Background(), model.WalkOptions{Workers: 1},
		model.RootSpec{Path: root, Idx: 0, Kind: model.KindDir})
	if err == nil {
		t.Fatal("WalkRoot returned nil; root-fatal expected")
	}
	if !errors.Is(err, syscall.ENOENT) {
		t.Errorf("root error = %v; want ENOENT", err)
	}
}

func TestWalkerInjected_PerEntryMetadataErrorClassification(t *testing.T) {
	defer goleak.VerifyNone(t)
	parent := "/parent"
	// Three children: lstat returns EACCES, ENOENT, EIO respectively.
	// They all get dropped; their errors accumulate into runningErrs and
	// arrive on the final batch.
	f := &fakeFS{
		dirContents: map[string][]fakeEntry{
			parent: {
				{name: "perm", mode: 0o644},
				{name: "gone", mode: 0o644},
				{name: "io", mode: 0o644},
			},
		},
		lstatErr: map[string]error{
			"/parent/perm": syscall.EACCES,
			"/parent/gone": syscall.ENOENT,
			"/parent/io":   syscall.EIO,
		},
	}
	var permCalls []string
	w := newWalkerWithSource(f)
	w.SetPermReporter(func(p string) { permCalls = append(permCalls, p) })
	root := model.RootSpec{Path: parent, Idx: 0, Dev: 1, Ino: 1, Blocks: 8 * 512, Kind: model.KindDir}
	batches, err := runWalk(t, w, context.Background(), model.WalkOptions{Workers: 1}, root)
	if err != nil {
		t.Fatal(err)
	}
	if len(batches) != 1 {
		t.Fatalf("want 1 batch; got %d", len(batches))
	}
	got := batches[0].Errs
	want := model.ErrCounts{PermDenied: 1, NotFound: 1, Other: 1}
	if got != want {
		t.Errorf("ErrCounts = %+v; want %+v", got, want)
	}
	if len(permCalls) != 1 || permCalls[0] != "/parent/perm" {
		t.Errorf("perm reporter calls = %v; want [/parent/perm]", permCalls)
	}
}

func TestWalkerInjected_ErrCountsResetBetweenContinuedBatches(t *testing.T) {
	defer goleak.VerifyNone(t)
	// Build a fake with 5000 children. Inject a lstat EACCES on entry 100
	// (so PermDenied=1 lands on the FIRST batch, which flushes at 4096).
	// All 4095 other entries in the first 4096 process normally (one is
	// lost to EACCES, so the first batch carries 4095 entries +
	// PermDenied=1). The 4097..5000 range goes into the final batch with
	// runningErrs RESET (Continued: true emit reset it). Final ErrCounts
	// should be zero.
	parent := "/p"
	const N = 5000
	entries := make([]fakeEntry, N)
	lstatFor := make(map[string]fs.FileInfo, N)
	lstatErr := make(map[string]error)
	for i := 0; i < N; i++ {
		name := "f" + itoa(i)
		entries[i] = fakeEntry{name: name, mode: 0o644}
		full := parent + "/" + name
		if i == 100 {
			lstatErr[full] = syscall.EACCES
			continue
		}
		lstatFor[full] = makeFakeFile(name, 1024, 2, 1, uint64(1000+i))
	}
	f := &fakeFS{
		dirContents: map[string][]fakeEntry{parent: entries},
		lstatFor:    lstatFor,
		lstatErr:    lstatErr,
	}
	w := newWalkerWithSource(f)
	root := model.RootSpec{Path: parent, Idx: 0, Dev: 1, Ino: 1, Blocks: 8 * 512, Kind: model.KindDir}
	batches, err := runWalk(t, w, context.Background(), model.WalkOptions{Workers: 1}, root)
	if err != nil {
		t.Fatal(err)
	}
	// First batch is Continued:true with 4096 entries and PermDenied=1.
	// Final batch is Continued:false with the tail and PermDenied=0.
	if len(batches) != 2 {
		t.Fatalf("want 2 batches; got %d", len(batches))
	}
	if !batches[0].Continued || len(batches[0].Entries) != 4096 || batches[0].Errs.PermDenied != 1 {
		t.Errorf("first batch: Continued=%v Entries=%d PermDenied=%d; want true,4096,1",
			batches[0].Continued, len(batches[0].Entries), batches[0].Errs.PermDenied)
	}
	if batches[1].Continued {
		t.Errorf("final batch Continued=true; want false")
	}
	// The first batch consumed entries 0..4095 (with entry 100 dropped),
	// so it has 4095 entries... wait, no. The 4096-cap flush triggers when
	// working has 4096 entries. So we keep adding entries (skipping the
	// failed one) until working has 4096. That means entries 0..4096
	// (inclusive of 4096 but skipping 100) — 4096 entries went into the
	// first batch covering input range [0, 4097]. So 5000 - 4097 = 903
	// entries remain.
	if got := len(batches[1].Entries); got != N-4097 {
		t.Errorf("final batch entries=%d; want %d", got, N-4097)
	}
	if batches[1].Errs.PermDenied != 0 {
		t.Errorf("final batch PermDenied=%d; want 0 (errs reset after Continued emit)",
			batches[1].Errs.PermDenied)
	}
}

func TestWalkerInjected_ReaddirEACCESMidstreamNonRoot(t *testing.T) {
	defer goleak.VerifyNone(t)
	parent := "/parent"
	sub := "/parent/sub"
	// Root opens, lists sub. Sub opens, but readdir mid-stream returns
	// EACCES at entry index 2 (after a few entries have been read).
	subFI := &fakeFileInfo{
		name: "sub", mode: fs.ModeDir | 0o755,
		statSys: &syscall.Stat_t{Dev: fakeDev(1), Ino: 200, Nlink: fakeNlink(2), Blocks: 8},
	}
	subContents := []fakeEntry{
		{name: "a", mode: 0o644},
		{name: "b", mode: 0o644},
		{name: "c", mode: 0o644},
		{name: "d", mode: 0o644},
	}
	subLstats := map[string]fs.FileInfo{
		"/parent/sub/a": makeFakeFile("a", 10, 2, 1, 300),
		"/parent/sub/b": makeFakeFile("b", 10, 2, 1, 301),
		"/parent/sub/c": makeFakeFile("c", 10, 2, 1, 302),
		"/parent/sub/d": makeFakeFile("d", 10, 2, 1, 303),
	}
	f := &fakeFS{
		dirContents: map[string][]fakeEntry{
			parent: {{name: "sub", mode: fs.ModeDir}},
			sub:    subContents,
		},
		dirReadErr:   map[string]error{sub: syscall.EACCES},
		dirReadErrAt: map[string]int{sub: 2},
		lstatFor:     mergeLstats(map[string]fs.FileInfo{sub: subFI}, subLstats),
	}
	var permCalls []string
	w := newWalkerWithSource(f)
	w.SetPermReporter(func(p string) { permCalls = append(permCalls, p) })

	root := model.RootSpec{Path: parent, Idx: 0, Dev: 1, Ino: 1, Blocks: 8 * 512, Kind: model.KindDir}
	batches, err := runWalk(t, w, context.Background(), model.WalkOptions{Workers: 1}, root)
	if err != nil {
		t.Fatal(err)
	}
	var subBatch *model.DirBatch
	for i := range batches {
		if batches[i].DirPath == sub {
			subBatch = &batches[i]
		}
	}
	if subBatch == nil {
		t.Fatal("missing sub batch")
	}
	if !subBatch.ErrUnreadable {
		t.Errorf("sub ErrUnreadable=false; want true on 5b EACCES")
	}
	if subBatch.Errs.PermDenied != 1 {
		t.Errorf("sub PermDenied=%d; want 1", subBatch.Errs.PermDenied)
	}
	// First 2 entries (a, b) should have been processed before the EACCES.
	if len(subBatch.Entries) != 2 {
		t.Errorf("sub Entries=%d; want 2 (a, b — read before EACCES)", len(subBatch.Entries))
	}
	if len(permCalls) != 1 || permCalls[0] != sub {
		t.Errorf("perm reporter = %v; want [%s]", permCalls, sub)
	}
}

func TestWalkerInjected_ReaddirEACCESMidstreamRootFatal(t *testing.T) {
	defer goleak.VerifyNone(t)
	parent := "/root"
	f := &fakeFS{
		dirContents: map[string][]fakeEntry{
			parent: {{name: "a", mode: 0o644}, {name: "b", mode: 0o644}},
		},
		dirReadErr:   map[string]error{parent: syscall.EACCES},
		dirReadErrAt: map[string]int{parent: 0},
		lstatFor: map[string]fs.FileInfo{
			"/root/a": makeFakeFile("a", 10, 2, 1, 1),
			"/root/b": makeFakeFile("b", 10, 2, 1, 2),
		},
	}
	w := newWalkerWithSource(f)
	root := model.RootSpec{Path: parent, Idx: 0, Dev: 1, Ino: 1, Blocks: 8 * 512, Kind: model.KindDir}
	_, err := runWalk(t, w, context.Background(), model.WalkOptions{Workers: 1}, root)
	if err == nil {
		t.Fatal("root WalkRoot returned nil; want EACCES root-fatal")
	}
	if !errors.Is(err, syscall.EACCES) {
		t.Errorf("root err = %v; want EACCES", err)
	}
}

func TestWalkerInjected_ReaddirENOENTMidstreamNonRoot(t *testing.T) {
	defer goleak.VerifyNone(t)
	parent := "/parent"
	sub := "/parent/sub"
	subFI := &fakeFileInfo{
		name: "sub", mode: fs.ModeDir | 0o755,
		statSys: &syscall.Stat_t{Dev: fakeDev(1), Ino: 200, Nlink: fakeNlink(2), Blocks: 8},
	}
	f := &fakeFS{
		dirContents: map[string][]fakeEntry{
			parent: {{name: "sub", mode: fs.ModeDir}},
			sub:    {{name: "a", mode: 0o644}},
		},
		dirReadErr:   map[string]error{sub: syscall.ENOENT},
		dirReadErrAt: map[string]int{sub: 1},
		lstatFor: map[string]fs.FileInfo{
			sub:             subFI,
			"/parent/sub/a": makeFakeFile("a", 10, 2, 1, 5),
		},
	}
	w := newWalkerWithSource(f)
	root := model.RootSpec{Path: parent, Idx: 0, Dev: 1, Ino: 1, Blocks: 8 * 512, Kind: model.KindDir}
	batches, err := runWalk(t, w, context.Background(), model.WalkOptions{Workers: 1}, root)
	if err != nil {
		t.Fatal(err)
	}
	var subBatch *model.DirBatch
	for i := range batches {
		if batches[i].DirPath == sub {
			subBatch = &batches[i]
		}
	}
	if subBatch == nil {
		t.Fatal("missing sub batch")
	}
	if subBatch.ErrUnreadable {
		t.Errorf("5c ENOENT must not set ErrUnreadable")
	}
	if subBatch.Errs.NotFound != 1 {
		t.Errorf("sub NotFound=%d; want 1", subBatch.Errs.NotFound)
	}
}

func TestWalkerInjected_ReaddirOtherErrorMidstreamNonRoot(t *testing.T) {
	defer goleak.VerifyNone(t)
	parent := "/parent"
	sub := "/parent/sub"
	subFI := &fakeFileInfo{
		name: "sub", mode: fs.ModeDir | 0o755,
		statSys: &syscall.Stat_t{Dev: fakeDev(1), Ino: 200, Nlink: fakeNlink(2), Blocks: 8},
	}
	f := &fakeFS{
		dirContents: map[string][]fakeEntry{
			parent: {{name: "sub", mode: fs.ModeDir}},
			sub:    {{name: "a", mode: 0o644}},
		},
		dirReadErr:   map[string]error{sub: syscall.EIO},
		dirReadErrAt: map[string]int{sub: 1},
		lstatFor: map[string]fs.FileInfo{
			sub:             subFI,
			"/parent/sub/a": makeFakeFile("a", 10, 2, 1, 5),
		},
	}
	w := newWalkerWithSource(f)
	root := model.RootSpec{Path: parent, Idx: 0, Dev: 1, Ino: 1, Blocks: 8 * 512, Kind: model.KindDir}
	batches, err := runWalk(t, w, context.Background(), model.WalkOptions{Workers: 1}, root)
	if err != nil {
		t.Fatal(err)
	}
	var subBatch *model.DirBatch
	for i := range batches {
		if batches[i].DirPath == sub {
			subBatch = &batches[i]
		}
	}
	if subBatch == nil {
		t.Fatal("missing sub batch")
	}
	if subBatch.Errs.Other != 1 {
		t.Errorf("sub Other=%d; want 1 (EIO)", subBatch.Errs.Other)
	}
}

func TestWalkerInjected_CancellationDuringWalk(t *testing.T) {
	defer goleak.VerifyNone(t)
	parent := "/p"
	// Tree with a small fanout that gives the test time to cancel.
	dirEntries := make([]fakeEntry, 50)
	lstatFor := make(map[string]fs.FileInfo, 50)
	for i := 0; i < 50; i++ {
		name := "s" + itoa(i)
		dirEntries[i] = fakeEntry{name: name, mode: fs.ModeDir}
		lstatFor[parent+"/"+name] = &fakeFileInfo{
			name: name, mode: fs.ModeDir | 0o755,
			statSys: &syscall.Stat_t{Dev: fakeDev(1), Ino: uint64(100 + i), Nlink: fakeNlink(2), Blocks: 8},
		}
	}
	dc := map[string][]fakeEntry{parent: dirEntries}
	for i := 0; i < 50; i++ {
		dc[parent+"/s"+itoa(i)] = nil // empty
	}
	f := &fakeFS{
		dirContents: dc,
		lstatFor:    lstatFor,
	}
	w := newWalkerWithSource(f)

	root := model.RootSpec{Path: parent, Idx: 0, Dev: 1, Ino: 1, Blocks: 8 * 512, Kind: model.KindDir}
	ctx, cancel := context.WithCancel(context.Background())

	// Unbuffered sink: drainer goroutine reads it; outer goroutine cancels
	// after a brief delay so the walk is in flight when cancel fires.
	sink := make(chan model.ReducerInput)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range sink {
			// don't bother collecting; we only need to know the workers
			// honor cancellation without leaking or panicking.
		}
	}()
	go func() {
		time.Sleep(2 * time.Millisecond)
		cancel()
	}()
	err := w.WalkRoot(ctx, model.WalkOptions{Workers: 2}, root, sink)
	close(sink)
	<-done
	// Either nil (work finished before cancel) or context.Canceled — both
	// valid; what matters is no goroutine leak and no panic.
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Errorf("WalkRoot err = %v; want nil or context.Canceled", err)
	}
}

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

func mustWriteFile(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// fakeMatcher is a per-test exclude matcher for testing the
// Lstat → --exclude ordering invariant from PHASE_2.md § 4.2.4.
type fakeMatcher struct {
	excludeBasenames map[string]bool
	calls            []string // ordered list of basenames Match saw
}

func (m *fakeMatcher) Match(relPath, basename string) bool {
	m.calls = append(m.calls, basename)
	return m.excludeBasenames[basename]
}

// TestWalkerExcludeOrderingAfterLstat: a per-entry Lstat error must be
// classified into ErrCounts BEFORE --exclude has a chance to filter the
// entry (otherwise excluded entries would suppress their own metadata
// errors). Mix one entry with lstatErr=EACCES and one normal-but-excluded
// entry; assert PermDenied=1 (from Lstat failure) AND the matcher never
// saw the EACCES'd entry (Lstat returned early before invoking Match).
func TestWalkerExcludeOrderingAfterLstat(t *testing.T) {
	defer goleak.VerifyNone(t)
	parent := "/parent"
	f := &fakeFS{
		dirContents: map[string][]fakeEntry{
			parent: {
				{name: "perm", mode: 0o644}, // lstat returns EACCES
				{name: "keep", mode: 0o644}, // normal
				{name: "drop", mode: 0o644}, // normal but matcher excludes
			},
		},
		lstatFor: map[string]fs.FileInfo{
			"/parent/keep": makeFakeFile("keep", 100, 1, 1, 1001),
			"/parent/drop": makeFakeFile("drop", 100, 1, 1, 1002),
		},
		lstatErr: map[string]error{
			"/parent/perm": syscall.EACCES,
		},
	}
	matcher := &fakeMatcher{excludeBasenames: map[string]bool{"drop": true}}
	w := newWalkerWithSource(f)
	// Set a no-op perm reporter so the SetPermReporter path is exercised
	// (matches main.go wiring) without failing on unset.
	w.SetPermReporter(func(string) {})
	root := model.RootSpec{Path: parent, Idx: 0, Dev: 1, Ino: 1, Blocks: 8 * 512, Kind: model.KindDir}
	batches, err := runWalk(t, w, context.Background(), model.WalkOptions{
		Workers:  1,
		Excludes: matcher,
	}, root)
	if err != nil {
		t.Fatal(err)
	}
	if len(batches) != 1 {
		t.Fatalf("batches=%d; want 1", len(batches))
	}
	// PermDenied=1 from the Lstat-failed entry; the exclude check must
	// not have hidden it.
	if batches[0].Errs.PermDenied != 1 {
		t.Errorf("Errs.PermDenied=%d; want 1 (Lstat error must be classified before exclude)",
			batches[0].Errs.PermDenied)
	}
	// `keep` lands in the batch; `drop` excluded; `perm` errored out.
	if len(batches[0].Entries) != 1 || batches[0].Entries[0].Name != "keep" {
		t.Errorf("Entries=%v; want exactly [keep]", batches[0].Entries)
	}
	// Matcher must never have seen `perm` — Lstat failed first.
	for _, name := range matcher.calls {
		if name == "perm" {
			t.Errorf("matcher saw `perm` (Lstat-failed entry); exclude must run AFTER Lstat")
		}
	}
	// Matcher must have seen `keep` and `drop`.
	saw := map[string]bool{}
	for _, n := range matcher.calls {
		saw[n] = true
	}
	if !saw["keep"] || !saw["drop"] {
		t.Errorf("matcher.calls=%v; want both [keep drop]", matcher.calls)
	}
}

// TestWalker_OneFS_SkipsCrossDevDir: a directory entry whose injected
// Lstat returns a different Dev than the root is silently dropped (no
// DirJob pushed). Non-directory entries with mismatched Dev are still
// accounted. (PHASE_2.md § 4.2.2 / SPEC § 3.6 / § 10.)
//
// Also asserts:
//   - No verbose log is fired for the dropped subdir (SPEC § 10 silent).
//   - The exclude matcher never sees the foreign dir (proves -x runs
//     BEFORE --exclude per § 4.2.4 ordering).
func TestWalker_OneFS_SkipsCrossDevDir(t *testing.T) {
	defer goleak.VerifyNone(t)
	parent := "/parent"
	// root.Dev = 1. Children: ok (Dev=1, dir), foreign (Dev=2, dir),
	// crossfile (Dev=2, file).
	f := &fakeFS{
		dirContents: map[string][]fakeEntry{
			parent: {
				{name: "ok", mode: fs.ModeDir | 0o755},
				{name: "foreign", mode: fs.ModeDir | 0o755},
				{name: "crossfile", mode: 0o644},
			},
		},
		lstatFor: map[string]fs.FileInfo{
			"/parent/ok":        makeFakeDir("ok", 4096, 1, 100),
			"/parent/foreign":   makeFakeDir("foreign", 4096, 2, 200),
			"/parent/crossfile": makeFakeFile("crossfile", 50, 1, 2, 300),
		},
	}
	f.dirContents["/parent/ok"] = nil
	matcher := &fakeMatcher{} // never excludes anything; tracks calls
	var verboseCalls []string
	w := newWalkerWithSource(f)
	w.SetVerboseLogger(func(p string, _ error) { verboseCalls = append(verboseCalls, p) })
	root := model.RootSpec{Path: parent, Idx: 0, Dev: 1, Ino: 1, Blocks: 8 * 512, Kind: model.KindDir}
	batches, err := runWalk(t, w, context.Background(), model.WalkOptions{
		Workers:  1,
		OneFS:    true,
		Excludes: matcher,
	}, root)
	if err != nil {
		t.Fatal(err)
	}
	// We expect 2 batches: /parent (with crossfile as a leaf, foreign
	// dropped) and /parent/ok (empty subdir). foreign should never appear.
	var parentBatch *model.DirBatch
	var sawForeign bool
	for i := range batches {
		switch batches[i].DirPath {
		case parent:
			parentBatch = &batches[i]
		case "/parent/foreign":
			sawForeign = true
		}
	}
	if sawForeign {
		t.Errorf("-x failed: walker enumerated /parent/foreign (cross-fs dir should be dropped)")
	}
	if parentBatch == nil {
		t.Fatalf("missing /parent batch; got %d batches", len(batches))
	}
	if parentBatch.SubdirCount != 1 {
		t.Errorf("/parent SubdirCount=%d; want 1 (foreign dropped, only ok survives)", parentBatch.SubdirCount)
	}
	// crossfile (a non-dir entry with cross-Dev) IS still accounted.
	var sawCrossfile bool
	for _, e := range parentBatch.Entries {
		if e.Name == "crossfile" {
			sawCrossfile = true
		}
	}
	if !sawCrossfile {
		t.Errorf("-x dropped crossfile (a non-directory cross-fs entry); only directories should be dropped")
	}
	// Silent skip: no error counters bumped, no verbose log.
	if parentBatch.Errs.PermDenied != 0 || parentBatch.Errs.NotFound != 0 || parentBatch.Errs.Other != 0 {
		t.Errorf("-x bumped error counters: %+v; want zero (SPEC § 10 silent skip)", parentBatch.Errs)
	}
	for _, p := range verboseCalls {
		if strings.Contains(p, "foreign") {
			t.Errorf("-x fired verbose log for cross-fs dir %q (SPEC § 10 silent skip)", p)
		}
	}
	// Ordering: -x runs BEFORE --exclude, so the matcher never sees the
	// foreign entry. matcher.calls should NOT contain "foreign".
	for _, n := range matcher.calls {
		if n == "foreign" {
			t.Errorf("--exclude matcher saw foreign; -x must short-circuit first (PHASE_2.md § 4.2.4)")
		}
	}
}

// TestWalker_OneFS_PerRootIsolation: two WalkRoot calls on the same
// Walker with different root devices. Foreign subdirs in each are
// silently dropped against THAT walk's rootDev — confirming rootDev is
// per-WalkRoot, not cached on the Walker (SPEC § 3.6 "per-root").
func TestWalker_OneFS_PerRootIsolation(t *testing.T) {
	defer goleak.VerifyNone(t)
	// Build two parents on different Devs; each contains a same-dev
	// "keep" subdir and a foreign-dev "foreign" subdir.
	f := &fakeFS{
		dirContents: map[string][]fakeEntry{
			"/a": {
				{name: "keepA", mode: fs.ModeDir | 0o755},
				{name: "foreignA", mode: fs.ModeDir | 0o755},
			},
			"/a/keepA":    nil,
			"/a/foreignA": nil,
			"/b": {
				{name: "keepB", mode: fs.ModeDir | 0o755},
				{name: "foreignB", mode: fs.ModeDir | 0o755},
			},
			"/b/keepB":    nil,
			"/b/foreignB": nil,
		},
		lstatFor: map[string]fs.FileInfo{
			// Root /a: dev=10. keepA matches; foreignA is dev=20.
			"/a/keepA":    makeFakeDir("keepA", 4096, 10, 101),
			"/a/foreignA": makeFakeDir("foreignA", 4096, 20, 102),
			// Root /b: dev=20. keepB matches; foreignB is dev=10.
			// NB: foreignB's dev (10) IS /a's rootDev — proves we use
			// the CURRENT walk's rootDev, not the previous one.
			"/b/keepB":    makeFakeDir("keepB", 4096, 20, 201),
			"/b/foreignB": makeFakeDir("foreignB", 4096, 10, 202),
		},
	}
	w := newWalkerWithSource(f)
	// First walk: root /a, dev=10. Expect foreignA dropped, keepA survives.
	rootA := model.RootSpec{Path: "/a", Idx: 0, Dev: 10, Ino: 1, Blocks: 8 * 512, Kind: model.KindDir}
	batchesA, err := runWalk(t, w, context.Background(), model.WalkOptions{Workers: 1, OneFS: true}, rootA)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range batchesA {
		if strings.Contains(b.DirPath, "foreignA") {
			t.Errorf("first walk enumerated foreignA (dev=20 vs rootDev=10)")
		}
	}
	// Second walk: root /b, dev=20. foreignB has dev=10 which matched
	// /a's rootDev — but the walker must compare against /b's rootDev now.
	rootB := model.RootSpec{Path: "/b", Idx: 0, Dev: 20, Ino: 1, Blocks: 8 * 512, Kind: model.KindDir}
	batchesB, err := runWalk(t, w, context.Background(), model.WalkOptions{Workers: 1, OneFS: true}, rootB)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range batchesB {
		if strings.Contains(b.DirPath, "foreignB") {
			t.Errorf("second walk enumerated foreignB (dev=10 vs rootDev=20)")
		}
	}
	// Sanity: each walk produced its keep subdir's batch.
	var sawKeepA, sawKeepB bool
	for _, b := range batchesA {
		if b.DirPath == "/a/keepA" {
			sawKeepA = true
		}
	}
	for _, b := range batchesB {
		if b.DirPath == "/b/keepB" {
			sawKeepB = true
		}
	}
	if !sawKeepA {
		t.Errorf("first walk dropped keepA (same-dev should survive)")
	}
	if !sawKeepB {
		t.Errorf("second walk dropped keepB (same-dev should survive)")
	}
}

// TestWalker_L_LeafSymlinkResolvedToTarget: under -L, a symlink-to-file
// is replaced by its target's stat; the Entry's (Dev, Ino, Bytes) come
// from the target, so multiple symlinks to the same target dedup via
// leafInodes.
func TestWalker_L_LeafSymlinkResolvedToTarget(t *testing.T) {
	defer goleak.VerifyNone(t)
	parent := "/p"
	f := &fakeFS{
		dirContents: map[string][]fakeEntry{
			parent: {
				{name: "link", mode: fs.ModeSymlink | 0o777},
			},
		},
		lstatFor: map[string]fs.FileInfo{
			"/p/link": &fakeFileInfo{name: "link", size: 6, mode: fs.ModeSymlink | 0o777,
				statSys: &syscall.Stat_t{Dev: fakeDev(1), Ino: 999, Nlink: fakeNlink(1), Blocks: 1}},
		},
		statFor: map[string]fs.FileInfo{
			"/p/link": makeFakeFile("target", 200, 8, 1, 42), // target dev=1 ino=42
		},
	}
	w := newWalkerWithSource(f)
	root := model.RootSpec{Path: parent, Idx: 0, Dev: 1, Ino: 1, Blocks: 8 * 512, Kind: model.KindDir}
	batches, err := runWalk(t, w, context.Background(), model.WalkOptions{Workers: 1, FollowSymlinks: true}, root)
	if err != nil {
		t.Fatal(err)
	}
	if len(batches) != 1 || len(batches[0].Entries) != 1 {
		t.Fatalf("batches=%d entries=%d; want 1,1", len(batches), len(batches[0].Entries))
	}
	e := batches[0].Entries[0]
	// Entry kind = target's kind (file), inode = target's, bytes = target's.
	if e.Kind != model.KindFile {
		t.Errorf("Kind=%v; want KindFile (target was followed)", e.Kind)
	}
	if e.Ino != 42 {
		t.Errorf("Ino=%d; want 42 (target inode, not symlink's 999)", e.Ino)
	}
	if e.Bytes != 8*512 {
		t.Errorf("Bytes=%d; want %d (target's blocks*512)", e.Bytes, 8*512)
	}
}

// TestWalker_L_BrokenSymlinkErrf: -L target ENOENT → unconditional
// `cannot access ...` via brokenSym callback + Other++ (NOT verbose-
// gated). PHASE_2.md § 4.2.3 step 2.
func TestWalker_L_BrokenSymlinkErrf(t *testing.T) {
	defer goleak.VerifyNone(t)
	parent := "/p"
	f := &fakeFS{
		dirContents: map[string][]fakeEntry{
			parent: {{name: "broken", mode: fs.ModeSymlink | 0o777}},
		},
		lstatFor: map[string]fs.FileInfo{
			"/p/broken": &fakeFileInfo{name: "broken", size: 6, mode: fs.ModeSymlink | 0o777,
				statSys: &syscall.Stat_t{Dev: fakeDev(1), Ino: 999, Nlink: fakeNlink(1), Blocks: 1}},
		},
		statErr: map[string]error{"/p/broken": syscall.ENOENT},
	}
	var brokenCalls []string
	var verboseCalls []string
	w := newWalkerWithSource(f)
	w.SetBrokenSymlinkReporter(func(p string) { brokenCalls = append(brokenCalls, p) })
	w.SetVerboseLogger(func(p string, _ error) { verboseCalls = append(verboseCalls, p) })
	root := model.RootSpec{Path: parent, Idx: 0, Dev: 1, Ino: 1, Blocks: 8 * 512, Kind: model.KindDir}
	batches, err := runWalk(t, w, context.Background(), model.WalkOptions{Workers: 1, FollowSymlinks: true}, root)
	if err != nil {
		t.Fatal(err)
	}
	if len(brokenCalls) != 1 || brokenCalls[0] != "/p/broken" {
		t.Errorf("brokenCalls=%v; want [/p/broken]", brokenCalls)
	}
	if len(verboseCalls) != 0 {
		t.Errorf("verboseCalls=%v; broken symlink should use the UNCONDITIONAL Errf channel, not verbose", verboseCalls)
	}
	if batches[0].Errs.Other != 1 {
		t.Errorf("Errs.Other=%d; want 1 (broken -L symlink bumps Other)", batches[0].Errs.Other)
	}
	if len(batches[0].Entries) != 0 {
		t.Errorf("Entries=%v; broken symlink should be dropped", batches[0].Entries)
	}
}

// TestWalker_L_TargetEACCES: -L target stat returns EACCES →
// sentinel + PermDenied++ (NOT Other). SPEC § 6.2 step 3.
func TestWalker_L_TargetEACCES(t *testing.T) {
	defer goleak.VerifyNone(t)
	parent := "/p"
	f := &fakeFS{
		dirContents: map[string][]fakeEntry{
			parent: {{name: "perm", mode: fs.ModeSymlink | 0o777}},
		},
		lstatFor: map[string]fs.FileInfo{
			"/p/perm": &fakeFileInfo{name: "perm", size: 6, mode: fs.ModeSymlink | 0o777,
				statSys: &syscall.Stat_t{Dev: fakeDev(1), Ino: 999, Nlink: fakeNlink(1), Blocks: 1}},
		},
		statErr: map[string]error{"/p/perm": syscall.EACCES},
	}
	var permCalls []string
	w := newWalkerWithSource(f)
	w.SetPermReporter(func(p string) { permCalls = append(permCalls, p) })
	root := model.RootSpec{Path: parent, Idx: 0, Dev: 1, Ino: 1, Blocks: 8 * 512, Kind: model.KindDir}
	batches, err := runWalk(t, w, context.Background(), model.WalkOptions{Workers: 1, FollowSymlinks: true}, root)
	if err != nil {
		t.Fatal(err)
	}
	if len(permCalls) != 1 || permCalls[0] != "/p/perm" {
		t.Errorf("permCalls=%v; want [/p/perm]", permCalls)
	}
	if batches[0].Errs.PermDenied != 1 {
		t.Errorf("Errs.PermDenied=%d; want 1", batches[0].Errs.PermDenied)
	}
	if batches[0].Errs.Other != 0 {
		t.Errorf("Errs.Other=%d; want 0 (EACCES should not bump Other)", batches[0].Errs.Other)
	}
}

// TestWalker_L_DirSymlinkPushedAsSubdir: -L symlink-to-dir is enqueued
// as a child DirJob with the resolved (dev, ino, blocks) but the
// symlink path used as the user-visible Path.
func TestWalker_L_DirSymlinkPushedAsSubdir(t *testing.T) {
	defer goleak.VerifyNone(t)
	parent := "/p"
	f := &fakeFS{
		dirContents: map[string][]fakeEntry{
			parent: {{name: "link", mode: fs.ModeSymlink | 0o777}},
			// The walker will enumerate /p/link (the symlink path) after
			// resolving it to the target directory.
			"/p/link": {{name: "child", mode: 0o644}},
		},
		lstatFor: map[string]fs.FileInfo{
			"/p/link": &fakeFileInfo{name: "link", size: 9, mode: fs.ModeSymlink | 0o777,
				statSys: &syscall.Stat_t{Dev: fakeDev(1), Ino: 999, Nlink: fakeNlink(1), Blocks: 1}},
			"/p/link/child": makeFakeFile("child", 50, 1, 1, 123),
		},
		statFor: map[string]fs.FileInfo{
			"/p/link": makeFakeDir("target", 4096, 1, 555), // target dir dev=1 ino=555
		},
	}
	w := newWalkerWithSource(f)
	root := model.RootSpec{Path: parent, Idx: 0, Dev: 1, Ino: 1, Blocks: 8 * 512, Kind: model.KindDir}
	batches, err := runWalk(t, w, context.Background(), model.WalkOptions{Workers: 1, FollowSymlinks: true}, root)
	if err != nil {
		t.Fatal(err)
	}
	// Expect 2 batches: /p (with link as a subdir) and /p/link (with child).
	var sawLinkSubdir bool
	for _, b := range batches {
		if b.DirPath == "/p/link" {
			sawLinkSubdir = true
			if b.DirIno != 555 {
				t.Errorf("link subdir DirIno=%d; want 555 (target's inode)", b.DirIno)
			}
			if len(b.Entries) != 1 || b.Entries[0].Name != "child" {
				t.Errorf("link subdir entries=%v; want [child]", b.Entries)
			}
		}
	}
	if !sawLinkSubdir {
		t.Errorf("symlink-to-dir was not walked; -L missed dir resolution")
	}
}

// TestWalker_L_CycleSilentSkip: -L symlink to a directory that is in
// the ancestor stack triggers a silent skip + verbose log (SPEC § 6.2
// "skipped with a --verbose note"). NO error counter bump.
func TestWalker_L_CycleSilentSkip(t *testing.T) {
	defer goleak.VerifyNone(t)
	// /r and /r/loop -> .. (cycle).
	parent := "/r"
	f := &fakeFS{
		dirContents: map[string][]fakeEntry{
			parent: {{name: "loop", mode: fs.ModeSymlink | 0o777}},
		},
		lstatFor: map[string]fs.FileInfo{
			"/r/loop": &fakeFileInfo{name: "loop", size: 1, mode: fs.ModeSymlink | 0o777,
				statSys: &syscall.Stat_t{Dev: fakeDev(1), Ino: 999, Nlink: fakeNlink(1), Blocks: 1}},
		},
		statFor: map[string]fs.FileInfo{
			"/r/loop": makeFakeDir("r", 4096, 1, 1), // resolves back to /r itself (dev=1 ino=1)
		},
	}
	var cycleCalls []string
	var errorCalls []string
	w := newWalkerWithSource(f)
	w.SetCycleReporter(func(p string) { cycleCalls = append(cycleCalls, p) })
	w.SetVerboseLogger(func(p string, _ error) { errorCalls = append(errorCalls, p) })
	root := model.RootSpec{Path: parent, Idx: 0, Dev: 1, Ino: 1, Blocks: 8 * 512, Kind: model.KindDir}
	batches, err := runWalk(t, w, context.Background(), model.WalkOptions{Workers: 1, FollowSymlinks: true}, root)
	if err != nil {
		t.Fatal(err)
	}
	// Cycle skip uses the dedicated cycleLog channel — NOT the generic
	// verbose error logger. This keeps `skip <path>: directory cycle`
	// visually distinct from `walk error: ...` in --verbose output.
	if len(cycleCalls) != 1 || cycleCalls[0] != "/r/loop" {
		t.Errorf("cycleCalls=%v; want [/r/loop]", cycleCalls)
	}
	if len(errorCalls) != 0 {
		t.Errorf("errorCalls=%v; cycle skip MUST use SetCycleReporter, NOT SetVerboseLogger", errorCalls)
	}
	// NO error counter bump.
	if batches[0].Errs.Other != 0 || batches[0].Errs.PermDenied != 0 || batches[0].Errs.NotFound != 0 {
		t.Errorf("cycle silent-skip bumped error counters: %+v; want zero", batches[0].Errs)
	}
	// SubdirCount: 0 (loop not pushed).
	if batches[0].SubdirCount != 0 {
		t.Errorf("SubdirCount=%d; want 0 (cycle prevented push)", batches[0].SubdirCount)
	}
}

// TestWalker_L_OneFSRecheckOnResolvedTarget: -L -x. A symlink resolves
// to a directory on a different filesystem; the post-resolve -x check
// must drop it (PHASE_2.md § 4.2.3 step 6.2).
func TestWalker_L_OneFSRecheckOnResolvedTarget(t *testing.T) {
	defer goleak.VerifyNone(t)
	parent := "/p"
	f := &fakeFS{
		dirContents: map[string][]fakeEntry{
			parent: {{name: "linkToForeign", mode: fs.ModeSymlink | 0o777}},
		},
		lstatFor: map[string]fs.FileInfo{
			// The symlink's own dev IS the rootDev (so Lstat-stage -x
			// won't catch it; -L would dereference and the target is
			// on a different fs).
			"/p/linkToForeign": &fakeFileInfo{name: "linkToForeign", size: 5, mode: fs.ModeSymlink | 0o777,
				statSys: &syscall.Stat_t{Dev: fakeDev(1), Ino: 999, Nlink: fakeNlink(1), Blocks: 1}},
		},
		statFor: map[string]fs.FileInfo{
			// Target is a dir on dev=99 (foreign).
			"/p/linkToForeign": makeFakeDir("foreign", 4096, 99, 777),
		},
	}
	w := newWalkerWithSource(f)
	root := model.RootSpec{Path: parent, Idx: 0, Dev: 1, Ino: 1, Blocks: 8 * 512, Kind: model.KindDir}
	batches, err := runWalk(t, w, context.Background(), model.WalkOptions{Workers: 1, FollowSymlinks: true, OneFS: true}, root)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range batches {
		if b.DirPath == "/p/linkToForeign" {
			t.Errorf("-L -x: walker enumerated linkToForeign (resolved target is cross-fs; must be silently dropped)")
		}
	}
	if batches[0].SubdirCount != 0 {
		t.Errorf("SubdirCount=%d; want 0 (resolved-target -x dropped the symlink-to-foreign-dir)", batches[0].SubdirCount)
	}
}

// makeFakeDir produces a fakeFileInfo for a directory entry with the
// given dev/ino/blocks. Mode is fs.ModeDir | 0o755.
func makeFakeDir(name string, blocks int64, dev, ino uint64) *fakeFileInfo {
	return &fakeFileInfo{
		name: name,
		size: 4096,
		mode: fs.ModeDir | 0o755,
		statSys: &syscall.Stat_t{
			Dev:    fakeDev(dev),
			Ino:    ino,
			Nlink:  fakeNlink(2),
			Blocks: blocks / 512,
		},
	}
}

func mergeLstats(a, b map[string]fs.FileInfo) map[string]fs.FileInfo {
	out := make(map[string]fs.FileInfo, len(a)+len(b))
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}
