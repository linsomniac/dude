package reduce_test

import (
	"context"
	"testing"

	"github.com/jafo/dude/internal/histo"
	"github.com/jafo/dude/internal/model"
	"github.com/jafo/dude/internal/reduce"
)

// feed runs the reducer against an inline batch stream. Returns the final
// Result for inspection.
func feed(t *testing.T, opts reduce.ReducerOptions, roots []reduce.RootDescriptor, batches []model.ReducerInput) *reduce.Result {
	t.Helper()
	sink := make(chan model.ReducerInput, len(batches)+1)
	for _, b := range batches {
		sink <- b
	}
	close(sink)
	r := reduce.New(opts)
	res, err := r.Run(context.Background(), sink, roots)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return res
}

// TestReducerWorkedExample1HardlinkSingleRoot mirrors SPEC § 6.5 Worked
// Example 1: /r/a/f and /r/b/f are hardlinks (inode X, 100 bytes); /r/c/g
// is a regular file (inode Y, 50 bytes). Phase B.2 picks /r/a/f as owner
// because (FullPath, RootIdx) is lex-smaller; /r/b/f renders with 0 bytes.
func TestReducerWorkedExample1HardlinkSingleRoot(t *testing.T) {
	const (
		dev                    = uint64(1)
		inoR, inoA, inoB, inoC = uint64(100), uint64(101), uint64(102), uint64(103)
		inoX, inoY             = uint64(200), uint64(201)
	)

	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: dev, Ino: inoR, Kind: model.KindDir}},
	}
	batches := []model.ReducerInput{
		// /r itself: 3 subdirs, no leaves
		model.DirBatch{DirPath: "/r", DirDev: dev, DirIno: inoR, RootIdx: 0, Depth: 0, SubdirCount: 3, Continued: false},
		// /r/a: leaf f (inode X, 100B)
		model.DirBatch{DirPath: "/r/a", DirDev: dev, DirIno: inoA, RootIdx: 0, Depth: 1, Continued: false, Entries: []model.Entry{
			{Name: "f", Kind: model.KindFile, Dev: dev, Ino: inoX, Bytes: 100},
		}},
		// /r/b: leaf f (inode X, 100B — same hardlink)
		model.DirBatch{DirPath: "/r/b", DirDev: dev, DirIno: inoB, RootIdx: 0, Depth: 1, Continued: false, Entries: []model.Entry{
			{Name: "f", Kind: model.KindFile, Dev: dev, Ino: inoX, Bytes: 100},
		}},
		// /r/c: leaf g (inode Y, 50B)
		model.DirBatch{DirPath: "/r/c", DirDev: dev, DirIno: inoC, RootIdx: 0, Depth: 1, Continued: false, Entries: []model.Entry{
			{Name: "g", Kind: model.KindFile, Dev: dev, Ino: inoY, Bytes: 50},
		}},
	}
	// Phase 1 default: --count-links off, render depth 1.
	res := feed(t, reduce.ReducerOptions{RenderDepth: 1}, roots, batches)

	if got := res.Totals.Dirs; got != 4 {
		t.Errorf("Totals.Dirs = %d; want 4 (/r + /r/a + /r/b + /r/c)", got)
	}
	if res.Interrupted {
		t.Errorf("Interrupted = true; want false (no cancellation)")
	}
	// /r.Bytes = 100 (only X owned) + 50 (Y).
	if got := res.Roots[0].Node.Bytes; got != 150 {
		t.Errorf("/r.Bytes = %d; want 150 (100 owner + 50)", got)
	}
	if got := res.Roots[0].Node.Files; got != 2 {
		t.Errorf("/r.Files = %d; want 2 (owner + Y; loser not counted)", got)
	}
	// Find /r/a and /r/b children and check their OwnBytes/Files.
	var rA, rB, rC *model.DirNode
	for _, c := range res.Roots[0].Node.Children {
		switch c.Path {
		case "/r/a":
			rA = c
		case "/r/b":
			rB = c
		case "/r/c":
			rC = c
		}
	}
	if rA == nil || rB == nil || rC == nil {
		t.Fatalf("missing children; got %+v", res.Roots[0].Node.Children)
	}
	if rA.OwnBytes != 100 || rA.OwnFiles != 1 {
		t.Errorf("/r/a: OwnBytes=%d OwnFiles=%d; want 100,1", rA.OwnBytes, rA.OwnFiles)
	}
	if rB.OwnBytes != 0 || rB.OwnFiles != 0 {
		t.Errorf("/r/b: OwnBytes=%d OwnFiles=%d; want 0,0 (lost lex tiebreak to /r/a/f)", rB.OwnBytes, rB.OwnFiles)
	}
	if rC.OwnBytes != 50 || rC.OwnFiles != 1 {
		t.Errorf("/r/c: OwnBytes=%d OwnFiles=%d; want 50,1", rC.OwnBytes, rC.OwnFiles)
	}
}

// TestReducerWorkedExample1WithCountLinks: under -l, both /r/a/f and
// /r/b/f are accounted fully (matches du -l).
func TestReducerWorkedExample1WithCountLinks(t *testing.T) {
	const (
		dev                                = uint64(1)
		inoR, inoA, inoB, inoC, inoX, inoY = uint64(100), uint64(101), uint64(102), uint64(103), uint64(200), uint64(201)
	)
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: dev, Ino: inoR, Kind: model.KindDir}},
	}
	batches := []model.ReducerInput{
		model.DirBatch{DirPath: "/r", DirDev: dev, DirIno: inoR, RootIdx: 0, Depth: 0, Continued: false, SubdirCount: 3},
		model.DirBatch{DirPath: "/r/a", DirDev: dev, DirIno: inoA, RootIdx: 0, Depth: 1, Continued: false, Entries: []model.Entry{
			{Name: "f", Kind: model.KindFile, Dev: dev, Ino: inoX, Bytes: 100},
		}},
		model.DirBatch{DirPath: "/r/b", DirDev: dev, DirIno: inoB, RootIdx: 0, Depth: 1, Continued: false, Entries: []model.Entry{
			{Name: "f", Kind: model.KindFile, Dev: dev, Ino: inoX, Bytes: 100},
		}},
		model.DirBatch{DirPath: "/r/c", DirDev: dev, DirIno: inoC, RootIdx: 0, Depth: 1, Continued: false, Entries: []model.Entry{
			{Name: "g", Kind: model.KindFile, Dev: dev, Ino: inoY, Bytes: 50},
		}},
	}
	res := feed(t, reduce.ReducerOptions{RenderDepth: 1, CountLinks: true}, roots, batches)
	if got := res.Roots[0].Node.Bytes; got != 250 {
		t.Errorf("/r.Bytes = %d; want 250 (100+100+50 under -l)", got)
	}
	if got := res.Roots[0].Node.Files; got != 3 {
		t.Errorf("/r.Files = %d; want 3 under -l", got)
	}
}

// TestReducerWorkedExample2OverlappingFileOperand: dude . SPEC.md. Root 0
// walks /home/.../dude and produces a leaf for SPEC.md; root 1 is a
// RootEntry for SPEC.md directly. Both register sightings on the same
// leaf-inode; lex tie on FullPath → RootIdx 0 wins.
func TestReducerWorkedExample2OverlappingFileOperand(t *testing.T) {
	const (
		dev                      = uint64(1)
		inoR0, inoSpec, fileSize = uint64(100), uint64(200), int64(53000)
	)
	roots := []reduce.RootDescriptor{
		{Operand: ".", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: dev, Ino: inoR0, Kind: model.KindDir}},
		{Operand: "SPEC.md", Spec: model.RootSpec{Path: "/r/SPEC.md", Idx: 1, Dev: dev, Ino: inoSpec,
			Kind: model.KindFile, Blocks: fileSize, Size: fileSize}},
	}
	batches := []model.ReducerInput{
		model.DirBatch{DirPath: "/r", DirDev: dev, DirIno: inoR0, RootIdx: 0, Depth: 0, Continued: false, SubdirCount: 0,
			Entries: []model.Entry{
				{Name: "SPEC.md", Kind: model.KindFile, Dev: dev, Ino: inoSpec, Bytes: fileSize},
			}},
		model.RootEntry{Spec: roots[1].Spec},
	}
	res := feed(t, reduce.ReducerOptions{RenderDepth: 1}, roots, batches)
	// Root 0 owns the SPEC.md inode by lex tiebreak (RootIdx 0 < 1).
	if got := res.Roots[0].AttributedTo; got != -1 {
		t.Errorf("root 0 AttributedTo = %d; want -1 (owns its root inode)", got)
	}
	// Root 1 (SPEC.md leaf-root) lost the tiebreak; AttributedTo = 0.
	if got := res.Roots[1].AttributedTo; got != 0 {
		t.Errorf("root 1 AttributedTo = %d; want 0 (lost to root 0)", got)
	}
	// Root 0's section sums to fileSize (one row).
	if got := res.Roots[0].Node.Bytes; got != fileSize {
		t.Errorf("root 0 Bytes = %d; want %d", got, fileSize)
	}
	// Root 1's section sums to 0 (the leaf is a loser).
	if got := res.Roots[1].Node.Bytes; got != 0 {
		t.Errorf("root 1 Bytes = %d; want 0 (deduped away to root 0)", got)
	}
	// The loser leaf in root 1 has 0 bytes and 0 files.
	if len(res.Roots[1].Node.Leaves) != 1 {
		t.Fatalf("root 1 should have 1 leaf (the deduped SPEC.md); got %d", len(res.Roots[1].Node.Leaves))
	}
	loser := res.Roots[1].Node.Leaves[0]
	if loser.Bytes != 0 || loser.Files != 0 {
		t.Errorf("root 1 leaf: Bytes=%d Files=%d; want 0,0", loser.Bytes, loser.Files)
	}
}

// TestReducerWorkedExample3OverlappingDirOperands: dude /r /r/sub. S =
// inode of /r/sub. /r/sub is walked from BOTH operand contexts (RootIdx 0
// and 1). Phase B.1 picks the lex-min owner of S; same path + lower
// RootIdx → RootIdx 0 wins.
func TestReducerWorkedExample3OverlappingDirOperands(t *testing.T) {
	const (
		dev              = uint64(1)
		inoT, inoS, inoX = uint64(100), uint64(200), uint64(300)
		selfT, selfS     = int64(4096), int64(4096)
		fileX            = int64(100)
	)
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: dev, Ino: inoT, Kind: model.KindDir}},
		{Operand: "/r/sub", Spec: model.RootSpec{Path: "/r/sub", Idx: 1, Dev: dev, Ino: inoS, Kind: model.KindDir}},
	}
	batches := []model.ReducerInput{
		// Root 0 walks /r and /r/sub.
		model.DirBatch{DirPath: "/r", DirDev: dev, DirIno: inoT, DirBytes: selfT, RootIdx: 0, Depth: 0,
			Continued: false, SubdirCount: 1},
		model.DirBatch{DirPath: "/r/sub", DirDev: dev, DirIno: inoS, DirBytes: selfS, RootIdx: 0, Depth: 1,
			Continued: false, SubdirCount: 0, Entries: []model.Entry{
				{Name: "a", Kind: model.KindFile, Dev: dev, Ino: inoX, Bytes: fileX},
			}},
		// Root 1 walks /r/sub.
		model.DirBatch{DirPath: "/r/sub", DirDev: dev, DirIno: inoS, DirBytes: selfS, RootIdx: 1, Depth: 0,
			Continued: false, SubdirCount: 0, Entries: []model.Entry{
				{Name: "a", Kind: model.KindFile, Dev: dev, Ino: inoX, Bytes: fileX},
			}},
	}
	res := feed(t, reduce.ReducerOptions{RenderDepth: 1}, roots, batches)
	// Root 0's section: /r.Bytes should be selfT + selfS + fileX = 8292.
	want0 := selfT + selfS + fileX
	if got := res.Roots[0].Node.Bytes; got != want0 {
		t.Errorf("root 0 (/r) Bytes = %d; want %d (selfT + selfS + fileX)", got, want0)
	}
	// Root 1's section: /r/sub.Bytes should be 0 (lost the dir tiebreak).
	if got := res.Roots[1].Node.Bytes; got != 0 {
		t.Errorf("root 1 (/r/sub) Bytes = %d; want 0 (attributed to root 0)", got)
	}
	// Root 0 owns its own root inode T.
	if got := res.Roots[0].AttributedTo; got != -1 {
		t.Errorf("root 0 AttributedTo = %d; want -1", got)
	}
	// Root 1's root inode S is owned by root 0's /r/sub sighting → AttributedTo = 0.
	if got := res.Roots[1].AttributedTo; got != 0 {
		t.Errorf("root 1 AttributedTo = %d; want 0", got)
	}
}

// TestReducerEmptyDirCreatesDirNode: a root that emits exactly one batch
// (empty dir) gets a DirNode with no leaves and 0 bytes.
// TestReducerShallowSkipsRollup builds a two-level tree and asserts
// that under --shallow each Node.Bytes equals its OwnBytes (no
// rollup), Totals.Bytes = Σ root.OwnBytes, and the renderer-facing
// Bytes/Files fields are populated branch-free via copyOwnToTotal
// (PHASE_2.md § 4.4.1).
func TestReducerShallowSkipsRollup(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
	}
	batches := []model.ReducerInput{
		// Root /r — self 4096; direct leaf /r/f1 (50 bytes).
		model.DirBatch{DirPath: "/r", DirDev: 1, DirIno: 100, DirBytes: 4096, RootIdx: 0, Depth: 0, Continued: false, SubdirCount: 1,
			Entries: []model.Entry{{Name: "f1", Kind: model.KindFile, Dev: 1, Ino: 200, Bytes: 50}}},
		// Subdir /r/sub — self 4096; one leaf /r/sub/f2 (1000 bytes).
		model.DirBatch{DirPath: "/r/sub", DirDev: 1, DirIno: 101, DirBytes: 4096, RootIdx: 0, Depth: 1, Continued: false,
			Entries: []model.Entry{{Name: "f2", Kind: model.KindFile, Dev: 1, Ino: 201, Bytes: 1000}}},
	}

	// Non-shallow baseline: rolled up bytes should be 4096+50 + 4096+1000 = 9242.
	resNorm := feed(t, reduce.ReducerOptions{RenderDepth: 1}, roots, batches)
	if resNorm.Totals.Bytes != 9242 {
		t.Errorf("non-shallow Totals.Bytes = %d; want 9242 (rolled up)", resNorm.Totals.Bytes)
	}

	// Shallow: root.Bytes = OwnBytes (4096 + 50 = 4146).
	resShallow := feed(t, reduce.ReducerOptions{RenderDepth: 1, Shallow: true}, roots, batches)
	rootNode := resShallow.Roots[0].Node
	if rootNode.OwnBytes != 4146 {
		t.Errorf("shallow root.OwnBytes = %d; want 4146 (self 4096 + leaf 50)", rootNode.OwnBytes)
	}
	if rootNode.Bytes != rootNode.OwnBytes {
		t.Errorf("shallow root.Bytes = %d; want %d (== OwnBytes via copyOwnToTotal)",
			rootNode.Bytes, rootNode.OwnBytes)
	}
	if rootNode.Files != rootNode.OwnFiles {
		t.Errorf("shallow root.Files = %d; want %d (== OwnFiles via copyOwnToTotal)",
			rootNode.Files, rootNode.OwnFiles)
	}
	if resShallow.Totals.Bytes != 4146 {
		t.Errorf("shallow Totals.Bytes = %d; want 4146 (Σ root.OwnBytes)", resShallow.Totals.Bytes)
	}
	// The /r/sub child node should also have Bytes = OwnBytes (4096 self
	// + 1000 leaf = 5096), not the rolled-up 5096+anything.
	if len(rootNode.Children) != 1 {
		t.Fatalf("shallow children = %d; want 1", len(rootNode.Children))
	}
	sub := rootNode.Children[0]
	if sub.Bytes != sub.OwnBytes {
		t.Errorf("shallow sub.Bytes = %d; want OwnBytes %d", sub.Bytes, sub.OwnBytes)
	}
	if sub.OwnBytes != 5096 {
		t.Errorf("shallow sub.OwnBytes = %d; want 5096 (4096+1000)", sub.OwnBytes)
	}
}

// fakeProgress captures per-call counts so the reducer's Phase A hook
// can be unit-tested without dragging in the real ticker.
type fakeProgress struct {
	entries      int
	entryBytes   int64
	errs         int
	dirs         int
	currentPaths []string
}

func (f *fakeProgress) AddEntry(bytes int64) {
	f.entries++
	f.entryBytes += bytes
}
func (f *fakeProgress) AddErrs(_ model.ErrCounts) { f.errs++ }
func (f *fakeProgress) AddDir(path string) {
	f.dirs++
	f.currentPaths = append(f.currentPaths, path)
}

// TestReducerProgressHookDispatch: AddEntry/AddErrs/AddDir are called
// from Phase A. AddEntry fires per entry (including the synthetic
// RootEntry path); AddErrs fires only when batch.Errs is non-zero;
// AddDir fires only on Continued:false batches.
func TestReducerProgressHookDispatch(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
		{Operand: "/f", Spec: model.RootSpec{Path: "/f", Idx: 1, Dev: 1, Ino: 200, Blocks: 50, Size: 50, Kind: model.KindFile}},
	}
	batches := []model.ReducerInput{
		// Two batches for /r: a Continued:true with 2 entries + zero
		// errs (AddDir should NOT fire here), then a Continued:false
		// with 1 entry + Errs{PermDenied:1} (AddDir + AddErrs both
		// fire).
		model.DirBatch{
			DirPath: "/r", DirDev: 1, DirIno: 100, DirBytes: 4096,
			RootIdx: 0, Depth: 0, Continued: true,
			Entries: []model.Entry{
				{Name: "a", Kind: model.KindFile, Dev: 1, Ino: 300, Bytes: 10},
				{Name: "b", Kind: model.KindFile, Dev: 1, Ino: 301, Bytes: 20},
			},
		},
		model.DirBatch{
			DirPath: "/r", DirDev: 1, DirIno: 100, DirBytes: 4096,
			RootIdx: 0, Depth: 0, Continued: false,
			Entries: []model.Entry{
				{Name: "c", Kind: model.KindFile, Dev: 1, Ino: 302, Bytes: 30},
			},
			Errs: model.ErrCounts{PermDenied: 1},
		},
		// RootEntry: the file-as-operand path. handleRootEntry must
		// also call AddEntry (codex M9 finding 1 regression).
		model.RootEntry{Spec: roots[1].Spec},
	}
	fp := &fakeProgress{}
	feed(t, reduce.ReducerOptions{RenderDepth: 1, Progress: fp}, roots, batches)
	// 3 entries from DirBatches + 1 from RootEntry = 4.
	if fp.entries != 4 {
		t.Errorf("AddEntry calls = %d; want 4 (3 DirBatch entries + 1 RootEntry)", fp.entries)
	}
	// 10 + 20 + 30 = 60 from dir batches; +50 from root file = 110.
	if fp.entryBytes != 110 {
		t.Errorf("AddEntry total bytes = %d; want 110", fp.entryBytes)
	}
	// AddErrs fired exactly once (the Continued:false batch had
	// PermDenied=1; the Continued:true had zero errs).
	if fp.errs != 1 {
		t.Errorf("AddErrs calls = %d; want 1 (only the non-zero batch)", fp.errs)
	}
	// AddDir fired exactly once (only on the final Continued:false batch).
	if fp.dirs != 1 {
		t.Errorf("AddDir calls = %d; want 1 (only the final batch)", fp.dirs)
	}
	if len(fp.currentPaths) != 1 || fp.currentPaths[0] != "/r" {
		t.Errorf("AddDir paths = %v; want [/r]", fp.currentPaths)
	}
}

func TestReducerEmptyDirCreatesDirNode(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
	}
	batches := []model.ReducerInput{
		model.DirBatch{DirPath: "/r", DirDev: 1, DirIno: 100, DirBytes: 4096, RootIdx: 0, Depth: 0, Continued: false},
	}
	res := feed(t, reduce.ReducerOptions{RenderDepth: 1}, roots, batches)
	if res.Roots[0].Node.Bytes != 4096 {
		t.Errorf("empty root: Bytes = %d; want 4096 (just SelfBytes)", res.Roots[0].Node.Bytes)
	}
	if res.Roots[0].Node.Files != 0 {
		t.Errorf("empty root: Files = %d; want 0", res.Roots[0].Node.Files)
	}
	if len(res.Roots[0].Node.Leaves) != 0 || len(res.Roots[0].Node.Children) != 0 {
		t.Errorf("empty root: %d leaves, %d children; want 0,0",
			len(res.Roots[0].Node.Leaves), len(res.Roots[0].Node.Children))
	}
}

// TestReducerCancellationProducesPartialResult: ctx is cancelled before
// the sink is drained; Phase B/C still run on whatever arrived, and the
// Result.Interrupted flag is set.
func TestReducerCancellationProducesPartialResult(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
	}

	sink := make(chan model.ReducerInput, 4)
	// One batch only; cancel before draining the rest.
	sink <- model.DirBatch{DirPath: "/r", DirDev: 1, DirIno: 100, DirBytes: 4096, RootIdx: 0, Depth: 0, Continued: false}
	close(sink)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel BEFORE Run starts

	r := reduce.New(reduce.ReducerOptions{RenderDepth: 1})
	res, err := r.Run(ctx, sink, roots)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Interrupted {
		t.Errorf("Interrupted = false; want true (ctx cancelled)")
	}
	// Partial state still consistent: root walked once, 4096 bytes from
	// SelfBytes, 1 dir counted.
	if res.Totals.Dirs != 1 {
		t.Errorf("Totals.Dirs = %d; want 1", res.Totals.Dirs)
	}
}

// TestReducerUnstartedRootSurvives: a root never gets any sink event
// (cancellation past dispatch). The placeholder RootInfo still appears in
// Result.Roots with AttributedTo=-1 and zero-byte node.
func TestReducerUnstartedRootSurvives(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/walked", Spec: model.RootSpec{Path: "/walked", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
		{Operand: "/unwalked", Spec: model.RootSpec{Path: "/unwalked", Idx: 1, Dev: 1, Ino: 200, Kind: model.KindDir}},
	}
	batches := []model.ReducerInput{
		model.DirBatch{DirPath: "/walked", DirDev: 1, DirIno: 100, DirBytes: 4096, RootIdx: 0, Depth: 0, Continued: false},
	}
	res := feed(t, reduce.ReducerOptions{RenderDepth: 1}, roots, batches)
	if len(res.Roots) != 2 {
		t.Fatalf("want 2 roots; got %d", len(res.Roots))
	}
	if res.Roots[1].Operand != "/unwalked" {
		t.Errorf("unwalked operand missing")
	}
	if res.Roots[1].AttributedTo != -1 {
		t.Errorf("unwalked AttributedTo = %d; want -1", res.Roots[1].AttributedTo)
	}
	if res.Roots[1].Node.Bytes != 0 || res.Roots[1].Node.Files != 0 {
		t.Errorf("unwalked node: Bytes=%d Files=%d; want 0,0",
			res.Roots[1].Node.Bytes, res.Roots[1].Node.Files)
	}
}

// TestReducerContinuedBatches: a single dir emits two Continued batches
// (one with Continued: true, one final). The reducer attaches both to the
// same DirNode and counts the dir exactly once.
func TestReducerContinuedBatches(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
	}
	batches := []model.ReducerInput{
		// First chunk: 2 entries, Continued: true. ErrCounts carry partial
		// per-batch counts.
		model.DirBatch{DirPath: "/r", DirDev: 1, DirIno: 100, RootIdx: 0, Depth: 0, Continued: true,
			Errs: model.ErrCounts{PermDenied: 1},
			Entries: []model.Entry{
				{Name: "a", Kind: model.KindFile, Dev: 1, Ino: 200, Bytes: 10},
				{Name: "b", Kind: model.KindFile, Dev: 1, Ino: 201, Bytes: 20},
			}},
		// Final chunk: 1 entry, Continued: false. ErrCounts here only.
		model.DirBatch{DirPath: "/r", DirDev: 1, DirIno: 100, RootIdx: 0, Depth: 0, Continued: false, SubdirCount: 0,
			Errs: model.ErrCounts{Other: 1},
			Entries: []model.Entry{
				{Name: "c", Kind: model.KindFile, Dev: 1, Ino: 202, Bytes: 30},
			}},
	}
	res := feed(t, reduce.ReducerOptions{RenderDepth: 1}, roots, batches)
	if res.Totals.Dirs != 1 {
		t.Errorf("Dirs = %d; want 1 (Continued batches don't double-count)", res.Totals.Dirs)
	}
	if res.Totals.PermDenied != 1 || res.Totals.OtherErrors != 1 {
		t.Errorf("Totals = %+v; want PermDenied=1, OtherErrors=1", res.Totals)
	}
	if res.Roots[0].Node.Files != 3 {
		t.Errorf("Files = %d; want 3 (all entries across both batches)", res.Roots[0].Node.Files)
	}
	if res.Roots[0].Node.Bytes != 60 {
		t.Errorf("Bytes = %d; want 60 (10+20+30)", res.Roots[0].Node.Bytes)
	}
}

// TestReducerFileRootEntry: a file-as-root operand (non-overlapping) is
// rendered as a single-row section.
func TestReducerFileRootEntry(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "f.txt", Spec: model.RootSpec{
			Path:   "/f.txt",
			Idx:    0,
			Dev:    1,
			Ino:    500,
			Blocks: 1024,
			Size:   500,
			Kind:   model.KindFile,
		}},
	}
	batches := []model.ReducerInput{
		model.RootEntry{Spec: roots[0].Spec},
	}
	res := feed(t, reduce.ReducerOptions{RenderDepth: 1}, roots, batches)
	if res.Roots[0].Node.Bytes != 1024 {
		t.Errorf("file root Bytes = %d; want 1024 (disk mode)", res.Roots[0].Node.Bytes)
	}
	if res.Roots[0].Node.Files != 1 {
		t.Errorf("file root Files = %d; want 1", res.Roots[0].Node.Files)
	}
	if res.Roots[0].AttributedTo != -1 {
		t.Errorf("file root AttributedTo = %d; want -1 (sole sighting)", res.Roots[0].AttributedTo)
	}
}

// TestReducerFileRootEntryApparent: a file-as-root operand in apparent
// mode uses Spec.Size, not Blocks.
func TestReducerFileRootEntryApparent(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "f.txt", Spec: model.RootSpec{
			Path: "/f.txt", Idx: 0, Dev: 1, Ino: 500,
			Blocks: 1024, Size: 500, Kind: model.KindFile,
		}},
	}
	batches := []model.ReducerInput{model.RootEntry{Spec: roots[0].Spec}}
	res := feed(t, reduce.ReducerOptions{RenderDepth: 1, ApparentSize: true}, roots, batches)
	if res.Roots[0].Node.Bytes != 500 {
		t.Errorf("apparent: file root Bytes = %d; want 500 (Size)", res.Roots[0].Node.Bytes)
	}
}

// TestReducerTotalsAggregateBytesAndFiles: Result.Totals.Bytes and
// Result.Totals.Files are populated from each root's Phase C rollup
// (PHASE_1.md § 4.5 / § 4.7 footer contract). Without this, the footer
// would report 0 even though the section totals are correct.
func TestReducerTotalsAggregateBytesAndFiles(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/a", Spec: model.RootSpec{Path: "/a", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
		{Operand: "/b", Spec: model.RootSpec{Path: "/b", Idx: 1, Dev: 1, Ino: 200, Kind: model.KindDir}},
	}
	batches := []model.ReducerInput{
		model.DirBatch{DirPath: "/a", DirDev: 1, DirIno: 100, DirBytes: 4096, RootIdx: 0, Depth: 0, Continued: false, Entries: []model.Entry{
			{Name: "x", Kind: model.KindFile, Dev: 1, Ino: 300, Bytes: 100},
		}},
		model.DirBatch{DirPath: "/b", DirDev: 1, DirIno: 200, DirBytes: 4096, RootIdx: 1, Depth: 0, Continued: false, Entries: []model.Entry{
			{Name: "y", Kind: model.KindFile, Dev: 1, Ino: 301, Bytes: 200},
		}},
	}
	res := feed(t, reduce.ReducerOptions{RenderDepth: 1}, roots, batches)
	wantBytes := int64(4096 + 100 + 4096 + 200)
	if res.Totals.Bytes != wantBytes {
		t.Errorf("Totals.Bytes = %d; want %d (sum of /a + /b rolled-up bytes)", res.Totals.Bytes, wantBytes)
	}
	if res.Totals.Files != 2 {
		t.Errorf("Totals.Files = %d; want 2", res.Totals.Files)
	}
}

// TestReducerUnstartedOverlapKeepsAttributedToNegOne: an overlapping
// operand /r/sub whose walk was cancelled before it started must still
// render with AttributedTo=-1 even though /r already populated the
// dirInodes sighting for the same inode (PHASE_1.md § 4.5 unstarted-root
// clause).
func TestReducerUnstartedOverlapKeepsAttributedToNegOne(t *testing.T) {
	const (
		dev          = uint64(1)
		inoR, inoS   = uint64(100), uint64(200)
		selfR, selfS = int64(4096), int64(4096)
	)
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: dev, Ino: inoR, Kind: model.KindDir}},
		{Operand: "/r/sub", Spec: model.RootSpec{Path: "/r/sub", Idx: 1, Dev: dev, Ino: inoS, Kind: model.KindDir}},
	}
	// Only root 0 emits batches; root 1 is "unstarted".
	batches := []model.ReducerInput{
		model.DirBatch{DirPath: "/r", DirDev: dev, DirIno: inoR, DirBytes: selfR, RootIdx: 0, Depth: 0, Continued: false, SubdirCount: 1},
		model.DirBatch{DirPath: "/r/sub", DirDev: dev, DirIno: inoS, DirBytes: selfS, RootIdx: 0, Depth: 1, Continued: false},
	}
	res := feed(t, reduce.ReducerOptions{RenderDepth: 1}, roots, batches)
	// Root 0 owns its own inode.
	if got := res.Roots[0].AttributedTo; got != -1 {
		t.Errorf("root 0 AttributedTo = %d; want -1", got)
	}
	// Root 1 was unstarted — even though root 0's walk populated the
	// dirInodes sighting for S, root 1 itself never registered → stays -1.
	if got := res.Roots[1].AttributedTo; got != -1 {
		t.Errorf("root 1 AttributedTo = %d; want -1 (unstarted root)", got)
	}
}

// TestReducerCountLinksClearsAttribution: under -l (CountLinks), no root
// is "attributed to" another — every overlapping sighting owns its
// bytes fully, so AttributedTo stays -1 for all (SPEC § 3.2, § 6.5).
func TestReducerCountLinksClearsAttribution(t *testing.T) {
	const (
		dev          = uint64(1)
		inoR, inoS   = uint64(100), uint64(200)
		selfR, selfS = int64(4096), int64(4096)
	)
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: dev, Ino: inoR, Kind: model.KindDir}},
		{Operand: "/r/sub", Spec: model.RootSpec{Path: "/r/sub", Idx: 1, Dev: dev, Ino: inoS, Kind: model.KindDir}},
	}
	batches := []model.ReducerInput{
		model.DirBatch{DirPath: "/r", DirDev: dev, DirIno: inoR, DirBytes: selfR, RootIdx: 0, Depth: 0, Continued: false, SubdirCount: 1},
		model.DirBatch{DirPath: "/r/sub", DirDev: dev, DirIno: inoS, DirBytes: selfS, RootIdx: 0, Depth: 1, Continued: false},
		model.DirBatch{DirPath: "/r/sub", DirDev: dev, DirIno: inoS, DirBytes: selfS, RootIdx: 1, Depth: 0, Continued: false},
	}
	res := feed(t, reduce.ReducerOptions{RenderDepth: 1, CountLinks: true}, roots, batches)
	for i, ri := range res.Roots {
		if ri.AttributedTo != -1 {
			t.Errorf("root %d AttributedTo = %d under -l; want -1 (every sighting fully owns)", i, ri.AttributedTo)
		}
	}
}

// TestReducerSpecialRootEntryApparent: a special-file (FIFO) root in
// apparent mode has 0 bytes.
func TestReducerSpecialRootEntryApparent(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "fifo", Spec: model.RootSpec{
			Path: "/fifo", Idx: 0, Dev: 1, Ino: 700,
			Blocks: 0, Size: 0, Kind: model.KindSpecial,
		}},
	}
	batches := []model.ReducerInput{model.RootEntry{Spec: roots[0].Spec}}
	res := feed(t, reduce.ReducerOptions{RenderDepth: 1, ApparentSize: true}, roots, batches)
	if res.Roots[0].Node.Bytes != 0 {
		t.Errorf("apparent fifo Bytes = %d; want 0", res.Roots[0].Node.Bytes)
	}
}

// TestDirNodeDepthPopulated verifies the reducer wires DirBatch.Depth
// into DirNode.Depth at Phase A creation time (PHASE_3.md § 4.2.3 model
// addition; needed by --tree rendering and the shallow histogram gate).
func TestDirNodeDepthPopulated(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
	}
	batches := []model.ReducerInput{
		model.DirBatch{DirPath: "/r", DirDev: 1, DirIno: 100, RootIdx: 0, Depth: 0, Continued: false, SubdirCount: 1},
		model.DirBatch{DirPath: "/r/a", DirDev: 1, DirIno: 101, RootIdx: 0, Depth: 1, Continued: false, SubdirCount: 1},
		model.DirBatch{DirPath: "/r/a/b", DirDev: 1, DirIno: 102, RootIdx: 0, Depth: 2, Continued: false},
	}
	res := feed(t, reduce.ReducerOptions{RenderDepth: 5}, roots, batches)
	root := res.Roots[0].Node
	if root.Depth != 0 {
		t.Errorf("root.Depth = %d; want 0", root.Depth)
	}
	if len(root.Children) != 1 {
		t.Fatalf("root.Children len = %d; want 1", len(root.Children))
	}
	a := root.Children[0]
	if a.Depth != 1 {
		t.Errorf("/r/a Depth = %d; want 1", a.Depth)
	}
	if len(a.Children) != 1 {
		t.Fatalf("/r/a.Children len = %d; want 1", len(a.Children))
	}
	b := a.Children[0]
	if b.Depth != 2 {
		t.Errorf("/r/a/b Depth = %d; want 2", b.Depth)
	}
}

// --- Phase 3 M4 histogram tests ---

// TestReducerSizeHisto: per-leaf bucket attribution under default dedup.
func TestReducerSizeHisto(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
	}
	batches := []model.ReducerInput{
		model.DirBatch{
			DirPath: "/r", DirDev: 1, DirIno: 100, RootIdx: 0, Depth: 0, Continued: false,
			Entries: []model.Entry{
				{Name: "small", Kind: model.KindFile, Dev: 1, Ino: 1, Bytes: 500}, // <1 KiB
				{Name: "big", Kind: model.KindFile, Dev: 1, Ino: 2, Bytes: 2048},  // 1-10 KiB
				{Name: "big2", Kind: model.KindFile, Dev: 1, Ino: 3, Bytes: 5000}, // 1-10 KiB
			},
		},
	}
	hs := &histo.Set{Size: &histo.Size{}}
	res := feed(t, reduce.ReducerOptions{RenderDepth: 1, Histo: hs}, roots, batches)
	if res.Histo != hs {
		t.Fatalf("Result.Histo pointer != opts.Histo")
	}
	if hs.Size.Counts[histo.Bucket0_1KiB] != 1 {
		t.Errorf("Bucket0_1KiB count = %d; want 1", hs.Size.Counts[histo.Bucket0_1KiB])
	}
	if hs.Size.Counts[histo.Bucket1_10KiB] != 2 {
		t.Errorf("Bucket1_10KiB count = %d; want 2", hs.Size.Counts[histo.Bucket1_10KiB])
	}
	if got := hs.Size.Bytes[histo.Bucket1_10KiB]; got != 2048+5000 {
		t.Errorf("Bucket1_10KiB bytes = %d; want %d", got, 2048+5000)
	}
}

// TestReducerExtHisto: per-extension grouping; only KindFile contributes.
func TestReducerExtHisto(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
	}
	batches := []model.ReducerInput{
		model.DirBatch{
			DirPath: "/r", DirDev: 1, DirIno: 100, RootIdx: 0, Depth: 0, Continued: false,
			Entries: []model.Entry{
				{Name: "a.log", Kind: model.KindFile, Dev: 1, Ino: 1, Bytes: 100},
				{Name: "b.LOG", Kind: model.KindFile, Dev: 1, Ino: 2, Bytes: 200},
				{Name: "link", Kind: model.KindSymlink, Dev: 1, Ino: 3, Bytes: 8}, // excluded
				{Name: "c", Kind: model.KindFile, Dev: 1, Ino: 4, Bytes: 50},      // no ext → ""
			},
		},
	}
	hs := &histo.Set{Ext: &histo.Ext{}}
	res := feed(t, reduce.ReducerOptions{RenderDepth: 1, Histo: hs}, roots, batches)
	_ = res
	if got := hs.Ext.Stats["log"]; got == nil || got.Count != 2 || got.Bytes != 300 {
		t.Errorf("log: %+v", got)
	}
	if got := hs.Ext.Stats[""]; got == nil || got.Count != 1 {
		t.Errorf("(none): %+v", got)
	}
	// Symlink should not be in any extension.
	for _, s := range hs.Ext.Stats {
		if s.Count > 0 && s.Bytes == 8 {
			t.Errorf("symlink leaked into ext histogram: %+v", s)
		}
	}
}

// TestReducerTreeHisto: per-dir owner contribution; depth + fanout.
func TestReducerTreeHisto(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
	}
	batches := []model.ReducerInput{
		model.DirBatch{DirPath: "/r", DirDev: 1, DirIno: 100, RootIdx: 0, Depth: 0, Continued: false, SubdirCount: 1,
			Entries: []model.Entry{
				{Name: "x", Kind: model.KindFile, Dev: 1, Ino: 1, Bytes: 100},
				{Name: "y", Kind: model.KindFile, Dev: 1, Ino: 2, Bytes: 100},
			},
		},
		model.DirBatch{DirPath: "/r/a", DirDev: 1, DirIno: 101, RootIdx: 0, Depth: 1, Continued: false},
	}
	hs := &histo.Set{Tree: &histo.Tree{}}
	res := feed(t, reduce.ReducerOptions{RenderDepth: 3, Histo: hs}, roots, batches)
	_ = res
	// 2 dirs walked. /r has fanout 3 (2 leaves + 1 child dir); /r/a has fanout 0.
	if hs.Tree.DepthCounts[0] != 1 {
		t.Errorf("DepthCounts[0] = %d; want 1", hs.Tree.DepthCounts[0])
	}
	if hs.Tree.DepthCounts[1] != 1 {
		t.Errorf("DepthCounts[1] = %d; want 1", hs.Tree.DepthCounts[1])
	}
	// /r has 3 children → Fanout1_9; /r/a has 0 → Fanout0.
	if hs.Tree.FanoutBuckets[histo.Fanout0] != 1 {
		t.Errorf("Fanout0 = %d; want 1", hs.Tree.FanoutBuckets[histo.Fanout0])
	}
	if hs.Tree.FanoutBuckets[histo.Fanout1_9] != 1 {
		t.Errorf("Fanout1_9 = %d; want 1", hs.Tree.FanoutBuckets[histo.Fanout1_9])
	}
}

// TestReducerHistoShallowGate: under --shallow, only operand-root direct
// leaves contribute to size/ext (matches Totals.Files semantic).
func TestReducerHistoShallowGate(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
	}
	batches := []model.ReducerInput{
		model.DirBatch{DirPath: "/r", DirDev: 1, DirIno: 100, RootIdx: 0, Depth: 0, Continued: false, SubdirCount: 1,
			Entries: []model.Entry{
				{Name: "top", Kind: model.KindFile, Dev: 1, Ino: 1, Bytes: 100}, // operand-root direct child
			},
		},
		model.DirBatch{DirPath: "/r/a", DirDev: 1, DirIno: 101, RootIdx: 0, Depth: 1, Continued: false,
			Entries: []model.Entry{
				{Name: "deep", Kind: model.KindFile, Dev: 1, Ino: 2, Bytes: 200}, // deep — should NOT contribute under shallow
			},
		},
	}
	hs := &histo.Set{Size: &histo.Size{}, Ext: &histo.Ext{}}
	res := feed(t, reduce.ReducerOptions{RenderDepth: 5, Shallow: true, Histo: hs}, roots, batches)
	if res.Totals.Files != 1 {
		t.Errorf("shallow totals.Files = %d; want 1 (only operand-root direct child)", res.Totals.Files)
	}
	// Under shallow, only "top" contributes to size histogram.
	var totalCount int64
	for _, c := range hs.Size.Counts {
		totalCount += c
	}
	if totalCount != 1 {
		t.Errorf("shallow size.count = %d; want 1 (count-conservation)", totalCount)
	}
}

// TestReducerHistoCountLinks: under -l, every sighting contributes.
func TestReducerHistoCountLinks(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
	}
	// Two hardlinks to the same inode under -l → 2 contributions.
	batches := []model.ReducerInput{
		model.DirBatch{
			DirPath: "/r", DirDev: 1, DirIno: 100, RootIdx: 0, Depth: 0, Continued: false,
			Entries: []model.Entry{
				{Name: "a", Kind: model.KindFile, Dev: 1, Ino: 1, Bytes: 1000},
				{Name: "b", Kind: model.KindFile, Dev: 1, Ino: 1, Bytes: 1000}, // same inode
			},
		},
	}
	hs := &histo.Set{Size: &histo.Size{}}
	_ = feed(t, reduce.ReducerOptions{RenderDepth: 1, CountLinks: true, Histo: hs}, roots, batches)
	// 1000 bytes < 1024 → Bucket0_1KiB. Under -l, both sightings contribute.
	if hs.Size.Counts[histo.Bucket0_1KiB] != 2 {
		t.Errorf("under -l, Bucket0_1KiB count = %d; want 2", hs.Size.Counts[histo.Bucket0_1KiB])
	}
}

// TestReducerHistoCountConservation: Σ size.count == Totals.Files in the
// default-dedup non-shallow case.
func TestReducerHistoCountConservation(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
	}
	batches := []model.ReducerInput{
		model.DirBatch{
			DirPath: "/r", DirDev: 1, DirIno: 100, RootIdx: 0, Depth: 0, Continued: false, SubdirCount: 1,
			Entries: []model.Entry{
				{Name: "a", Kind: model.KindFile, Dev: 1, Ino: 1, Bytes: 100},
				{Name: "b", Kind: model.KindFile, Dev: 1, Ino: 2, Bytes: 200},
			},
		},
		model.DirBatch{DirPath: "/r/sub", DirDev: 1, DirIno: 101, RootIdx: 0, Depth: 1, Continued: false,
			Entries: []model.Entry{
				{Name: "c", Kind: model.KindFile, Dev: 1, Ino: 3, Bytes: 300},
			},
		},
	}
	hs := &histo.Set{Size: &histo.Size{}}
	res := feed(t, reduce.ReducerOptions{RenderDepth: 5, Histo: hs}, roots, batches)
	var sum int64
	for _, c := range hs.Size.Counts {
		sum += c
	}
	if sum != res.Totals.Files {
		t.Errorf("count-conservation broken: Σ size.count=%d vs totals.files=%d", sum, res.Totals.Files)
	}
}
