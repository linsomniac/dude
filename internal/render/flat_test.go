package render

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jafo/dude/internal/model"
	"github.com/jafo/dude/internal/reduce"
	"github.com/jafo/dude/internal/units"
)

// runReducer is a tiny helper that runs reduce.New + Run on an inline batch
// stream. Lives here so render_test cases construct end-to-end fixtures
// without leaking the inline-feed glue into every test.
func runReducer(t *testing.T, opts reduce.ReducerOptions, roots []reduce.RootDescriptor, batches []model.ReducerInput) *reduce.Result {
	t.Helper()
	sink := make(chan model.ReducerInput, len(batches)+1)
	for _, b := range batches {
		sink <- b
	}
	close(sink)
	r := reduce.New(opts)
	res, err := r.Run(context.Background(), sink, roots)
	if err != nil {
		t.Fatalf("reduce.Run: %v", err)
	}
	return res
}

func TestFlatSingleDirRoot(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
	}
	batches := []model.ReducerInput{
		model.DirBatch{DirPath: "/r", DirDev: 1, DirIno: 100, DirBytes: 4096, RootIdx: 0, Depth: 0, Continued: false, Entries: []model.Entry{
			{Name: "a", Kind: model.KindFile, Dev: 1, Ino: 200, Bytes: 100},
			{Name: "b", Kind: model.KindFile, Dev: 1, Ino: 201, Bytes: 200},
		}},
	}
	result := runReducer(t, reduce.ReducerOptions{RenderDepth: 1}, roots, batches)

	var buf bytes.Buffer
	if err := Flat(&buf, result, FlatOpts{UnitsMode: units.ModeBytes, Sort: SortOpts{Key: KeySize}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	// Single-operand: no section header.
	if strings.Contains(out, "/r:") {
		t.Errorf("single-operand output should not have a section header; got:\n%s", out)
	}
	// /r/b first (bytes=200), /r/a second (bytes=100).
	if !strings.Contains(out, "200  /r/b") {
		t.Errorf("expected /r/b row; got:\n%s", out)
	}
	if !strings.Contains(out, "100  /r/a") {
		t.Errorf("expected /r/a row; got:\n%s", out)
	}
	if !strings.Contains(out, "total ·") {
		t.Errorf("footer missing 'total ·'; got:\n%s", out)
	}
	// Position check: /r/b row must appear before /r/a row.
	if strings.Index(out, "/r/b") > strings.Index(out, "/r/a") {
		t.Errorf("expected /r/b to sort before /r/a; got:\n%s", out)
	}
}

func TestFlatMultiOperandWithAttribution(t *testing.T) {
	// Worked Example 3 rendering: dude /r /r/sub.
	const (
		dev          = uint64(1)
		inoT, inoS   = uint64(100), uint64(200)
		selfT, selfS = int64(4096), int64(4096)
	)
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: dev, Ino: inoT, Kind: model.KindDir}},
		{Operand: "/r/sub", Spec: model.RootSpec{Path: "/r/sub", Idx: 1, Dev: dev, Ino: inoS, Kind: model.KindDir}},
	}
	batches := []model.ReducerInput{
		model.DirBatch{DirPath: "/r", DirDev: dev, DirIno: inoT, DirBytes: selfT, RootIdx: 0, Depth: 0, Continued: false, SubdirCount: 1},
		model.DirBatch{DirPath: "/r/sub", DirDev: dev, DirIno: inoS, DirBytes: selfS, RootIdx: 0, Depth: 1, Continued: false},
		model.DirBatch{DirPath: "/r/sub", DirDev: dev, DirIno: inoS, DirBytes: selfS, RootIdx: 1, Depth: 0, Continued: false},
	}
	result := runReducer(t, reduce.ReducerOptions{RenderDepth: 1}, roots, batches)

	var buf bytes.Buffer
	if err := Flat(&buf, result, FlatOpts{UnitsMode: units.ModeBytes, Sort: SortOpts{Key: KeySize}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	// Multi-operand: both section headers present.
	if !strings.Contains(out, "/r:") {
		t.Errorf("missing /r section header; got:\n%s", out)
	}
	if !strings.Contains(out, "/r/sub:") {
		t.Errorf("missing /r/sub section header; got:\n%s", out)
	}
	// /r/sub root inode attributed to /r.
	if !strings.Contains(out, "(root inode attributed to operand: /r)") {
		t.Errorf("missing attribution disclaimer; got:\n%s", out)
	}
}

func TestFlatInterruptedFooter(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
	}
	sink := make(chan model.ReducerInput, 4)
	sink <- model.DirBatch{DirPath: "/r", DirDev: 1, DirIno: 100, DirBytes: 4096, RootIdx: 0, Depth: 0, Continued: false}
	close(sink)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := reduce.New(reduce.ReducerOptions{RenderDepth: 1})
	result, err := r.Run(ctx, sink, roots)
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := Flat(&buf, result, FlatOpts{UnitsMode: units.ModeBytes, Sort: SortOpts{Key: KeySize}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "(interrupted)") {
		t.Errorf("interrupted-footer marker missing; got:\n%s", buf.String())
	}
}

func TestFlatTopNTruncates(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
	}
	entries := []model.Entry{}
	for i := 0; i < 10; i++ {
		entries = append(entries, model.Entry{
			Name: string(rune('a' + i)), Kind: model.KindFile, Dev: 1, Ino: uint64(200 + i), Bytes: int64(10 + i),
		})
	}
	batches := []model.ReducerInput{
		model.DirBatch{DirPath: "/r", DirDev: 1, DirIno: 100, DirBytes: 4096, RootIdx: 0, Depth: 0, Continued: false, Entries: entries},
	}
	result := runReducer(t, reduce.ReducerOptions{RenderDepth: 1}, roots, batches)

	var buf bytes.Buffer
	if err := Flat(&buf, result, FlatOpts{UnitsMode: units.ModeBytes, TopN: 3, Sort: SortOpts{Key: KeySize}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	// Count entry rows (lines starting with a digit).
	rowCount := 0
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		if line[0] >= '0' && line[0] <= '9' {
			// Only count entry rows, not the footer (which starts with the
			// total bytes also — but Top N truncates entries, not totals).
			// Distinguish by presence of "total · " in the footer.
			if strings.Contains(line, "total · ") {
				continue
			}
			rowCount++
		}
	}
	if rowCount != 3 {
		t.Errorf("TopN=3 should yield 3 entry rows; got %d:\n%s", rowCount, out)
	}
	// Totals must reflect all 10 files, not the truncated 3.
	if !strings.Contains(out, "10 files") {
		t.Errorf("footer should still show 10 files after TopN truncation; got:\n%s", out)
	}
}

// TestFlatNonDirRootAttributedTo verifies the SPEC § 9.1 / PHASE_1.md § 4.7
// rule that any operand whose root inode was attributed elsewhere prints
// the "(root inode attributed to operand: ...)" disclaimer — including
// non-directory (file/symlink/special) root operands, which renderSection
// routes through renderLeafRootSection.
func TestFlatNonDirRootAttributedTo(t *testing.T) {
	// dude . SPEC.md — root 1 (file) loses the tiebreak to root 0 (dir).
	roots := []reduce.RootDescriptor{
		{Operand: ".", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
		{Operand: "SPEC.md", Spec: model.RootSpec{Path: "/r/SPEC.md", Idx: 1, Dev: 1, Ino: 200,
			Kind: model.KindFile, Blocks: 53000, Size: 53000}},
	}
	batches := []model.ReducerInput{
		model.DirBatch{DirPath: "/r", DirDev: 1, DirIno: 100, RootIdx: 0, Depth: 0, Continued: false, Entries: []model.Entry{
			{Name: "SPEC.md", Kind: model.KindFile, Dev: 1, Ino: 200, Bytes: 53000},
		}},
		model.RootEntry{Spec: roots[1].Spec},
	}
	result := runReducer(t, reduce.ReducerOptions{RenderDepth: 1}, roots, batches)
	var buf bytes.Buffer
	if err := Flat(&buf, result, FlatOpts{UnitsMode: units.ModeBytes, Sort: SortOpts{Key: KeySize}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "(root inode attributed to operand: .)") {
		t.Errorf("non-dir root attribution disclaimer missing; got:\n%s", buf.String())
	}
}

func TestFlatHeaderAndDivider(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
	}
	batches := []model.ReducerInput{
		model.DirBatch{DirPath: "/r", DirDev: 1, DirIno: 100, RootIdx: 0, Depth: 0, Continued: false},
	}
	result := runReducer(t, reduce.ReducerOptions{RenderDepth: 1}, roots, batches)
	var buf bytes.Buffer
	if err := Flat(&buf, result, FlatOpts{UnitsMode: units.ModeBytes, Sort: SortOpts{Key: KeySize}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	lines := strings.Split(out, "\n")
	if lines[0] != "SIZE  PATH" {
		t.Errorf("first line = %q; want \"SIZE  PATH\"", lines[0])
	}
	// Divider line consisting of "─" characters somewhere before the footer.
	if !strings.Contains(out, strings.Repeat("─", 60)) {
		t.Errorf("missing divider line; got:\n%s", out)
	}
}

// TestFlatBarsHeader: --bars adds the BAR column to the header.
func TestFlatBarsHeader(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
	}
	batches := []model.ReducerInput{
		model.DirBatch{DirPath: "/r", DirDev: 1, DirIno: 100, RootIdx: 0, Depth: 0, Continued: false},
	}
	result := runReducer(t, reduce.ReducerOptions{RenderDepth: 1}, roots, batches)
	var buf bytes.Buffer
	if err := Flat(&buf, result, FlatOpts{UnitsMode: units.ModeBytes, Sort: SortOpts{Key: KeySize}, Bars: true}, time.Now()); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(buf.String(), "\n")
	if lines[0] != "SIZE  BAR     PATH" {
		t.Errorf("header with --bars = %q; want \"SIZE  BAR     PATH\"", lines[0])
	}
}

// TestFlatBarsRows: child rows include a 6-glyph bar between SIZE and PATH.
func TestFlatBarsRows(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
	}
	batches := []model.ReducerInput{
		model.DirBatch{
			DirPath: "/r", DirDev: 1, DirIno: 100, RootIdx: 0, Depth: 0, Continued: false,
			Entries: []model.Entry{
				{Name: "big", Kind: model.KindFile, Dev: 1, Ino: 1, Bytes: 1000},
				{Name: "med", Kind: model.KindFile, Dev: 1, Ino: 2, Bytes: 500},
				{Name: "small", Kind: model.KindFile, Dev: 1, Ino: 3, Bytes: 100},
				{Name: "zero", Kind: model.KindFile, Dev: 1, Ino: 4, Bytes: 0},
			},
		},
	}
	result := runReducer(t, reduce.ReducerOptions{RenderDepth: 1}, roots, batches)
	var buf bytes.Buffer
	if err := Flat(&buf, result, FlatOpts{UnitsMode: units.ModeBytes, Sort: SortOpts{Key: KeySize}, Bars: true}, time.Now()); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	// Largest row "big" (1000) should render as all-full.
	if !strings.Contains(out, "██████  /r/big") {
		t.Errorf("big row missing all-full bar; got:\n%s", out)
	}
	// Zero-byte row should render as all-light.
	if !strings.Contains(out, "░░░░░░  /r/zero") {
		t.Errorf("zero row missing all-light bar; got:\n%s", out)
	}
	// Mid-size row (500/1000 → 3 full / 3 light).
	if !strings.Contains(out, "███░░░  /r/med") {
		t.Errorf("med row missing half-bar; got:\n%s", out)
	}
}

// TestFlatBarsNonDirRoot: a leaf-as-operand renders a full bar when Bytes>0.
func TestFlatBarsNonDirRoot(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "f.txt", Spec: model.RootSpec{
			Path: "/f.txt", Idx: 0, Dev: 1, Ino: 500, Blocks: 1024, Size: 500, Kind: model.KindFile,
		}},
	}
	batches := []model.ReducerInput{model.RootEntry{Spec: roots[0].Spec}}
	result := runReducer(t, reduce.ReducerOptions{RenderDepth: 1}, roots, batches)
	var buf bytes.Buffer
	if err := Flat(&buf, result, FlatOpts{UnitsMode: units.ModeBytes, Sort: SortOpts{Key: KeySize}, Bars: true}, time.Now()); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if !strings.Contains(out, "██████  /f.txt") {
		t.Errorf("non-dir root missing full bar; got:\n%s", out)
	}
}

func TestFlatNonDirRoot(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "f.txt", Spec: model.RootSpec{
			Path: "/f.txt", Idx: 0, Dev: 1, Ino: 500, Blocks: 1024, Size: 500, Kind: model.KindFile,
		}},
	}
	batches := []model.ReducerInput{model.RootEntry{Spec: roots[0].Spec}}
	result := runReducer(t, reduce.ReducerOptions{RenderDepth: 1}, roots, batches)

	var buf bytes.Buffer
	if err := Flat(&buf, result, FlatOpts{UnitsMode: units.ModeBytes, Sort: SortOpts{Key: KeySize}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if !strings.Contains(out, "1024  /f.txt") {
		t.Errorf("expected single-row /f.txt; got:\n%s", out)
	}
	if strings.Contains(out, "f.txt:") {
		t.Errorf("single-operand non-dir root should not have a section header; got:\n%s", out)
	}
}
