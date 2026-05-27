package render

import (
	"bytes"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jafo/dude/internal/model"
	"github.com/jafo/dude/internal/reduce"
	"github.com/jafo/dude/internal/units"
)

// elapsedRE strips the volatile "· N.NNs" footer token so golden tests
// can compare bit-identical output regardless of run time (PHASE_3.md
// § 4.5 stripElapsed helper).
var elapsedRE = regexp.MustCompile(` · \d+\.\d+s`)

// stripElapsed removes the elapsed-time token from a rendered text block.
// Used by golden-file comparisons in both tree and flat renderers.
func stripElapsed(s string) string {
	return elapsedRE.ReplaceAllString(s, "")
}

// TestTreeHeaderAndDivider verifies the basic frame.
func TestTreeHeaderAndDivider(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
	}
	batches := []model.ReducerInput{
		model.DirBatch{DirPath: "/r", DirDev: 1, DirIno: 100, RootIdx: 0, Depth: 0, Continued: false},
	}
	result := runReducer(t, reduce.ReducerOptions{RenderDepth: 1}, roots, batches)
	var buf bytes.Buffer
	if err := Tree(&buf, result, TreeOpts{UnitsMode: units.ModeBytes, Sort: SortOpts{Key: KeySize}, Depth: 3}, time.Now()); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	lines := strings.Split(out, "\n")
	if lines[0] != "SIZE  PATH" {
		t.Errorf("header = %q", lines[0])
	}
	if !strings.Contains(out, strings.Repeat("─", 60)) {
		t.Errorf("missing divider; got:\n%s", out)
	}
	// Operand row is sized, not a header.
	if !strings.Contains(out, "0  /r") {
		t.Errorf("operand row missing; got:\n%s", out)
	}
}

// TestTreeDepthZero: only operand rows render, no descendants.
func TestTreeDepthZero(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
	}
	batches := []model.ReducerInput{
		model.DirBatch{
			DirPath: "/r", DirDev: 1, DirIno: 100, RootIdx: 0, Depth: 0, Continued: false,
			Entries: []model.Entry{
				{Name: "f", Kind: model.KindFile, Dev: 1, Ino: 1, Bytes: 100},
			},
		},
	}
	// RenderDepth must be >= 1 for reducer to keep operand-root Leaves
	// (matches main.go's max(1, depth) wiring).
	result := runReducer(t, reduce.ReducerOptions{RenderDepth: 1}, roots, batches)
	var buf bytes.Buffer
	if err := Tree(&buf, result, TreeOpts{UnitsMode: units.ModeBytes, Sort: SortOpts{Key: KeySize}, Depth: 0}, time.Now()); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if !strings.Contains(out, "100  /r") {
		t.Errorf("operand row missing; got:\n%s", out)
	}
	if strings.Contains(out, "├──") || strings.Contains(out, "└──") {
		t.Errorf("depth=0 should not show descendants; got:\n%s", out)
	}
}

// TestTreeIndentation: branch glyphs (├──, └──, │   ) appear at the right
// places.
func TestTreeIndentation(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
	}
	batches := []model.ReducerInput{
		model.DirBatch{
			DirPath: "/r", DirDev: 1, DirIno: 100, RootIdx: 0, Depth: 0, Continued: false,
			Entries: []model.Entry{
				{Name: "f1", Kind: model.KindFile, Dev: 1, Ino: 1, Bytes: 100},
				{Name: "f2", Kind: model.KindFile, Dev: 1, Ino: 2, Bytes: 50},
			},
		},
	}
	result := runReducer(t, reduce.ReducerOptions{RenderDepth: 1}, roots, batches)
	var buf bytes.Buffer
	if err := Tree(&buf, result, TreeOpts{UnitsMode: units.ModeBytes, Sort: SortOpts{Key: KeySize}, Depth: 3}, time.Now()); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	// SPEC § 9.2 column order: <prefix>SIZE  NAME.
	// f1 (100) sorts before f2 (50) under KeySize desc; f1 = ├── , f2 = └── .
	if !strings.Contains(out, "├── 100  f1") {
		t.Errorf("expected '├── 100  f1' (prefix-first); got:\n%s", out)
	}
	if !strings.Contains(out, "└── 50  f2") {
		t.Errorf("expected '└── 50  f2' (prefix-first); got:\n%s", out)
	}
}

// TestTreeBars: per-node bar scaling visible.
func TestTreeBars(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
	}
	batches := []model.ReducerInput{
		model.DirBatch{
			DirPath: "/r", DirDev: 1, DirIno: 100, RootIdx: 0, Depth: 0, Continued: false,
			Entries: []model.Entry{
				{Name: "big", Kind: model.KindFile, Dev: 1, Ino: 1, Bytes: 1000},
				{Name: "small", Kind: model.KindFile, Dev: 1, Ino: 2, Bytes: 100},
			},
		},
	}
	result := runReducer(t, reduce.ReducerOptions{RenderDepth: 1}, roots, batches)
	var buf bytes.Buffer
	if err := Tree(&buf, result, TreeOpts{UnitsMode: units.ModeBytes, Sort: SortOpts{Key: KeySize}, Bars: true, Depth: 3}, time.Now()); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if !strings.Contains(out, "SIZE  BAR     PATH") {
		t.Errorf("--bars header missing in tree mode; got:\n%s", out)
	}
	// Operand row is special-cased — full bar when Bytes>0.
	if !strings.Contains(out, "██████  /r") {
		t.Errorf("operand row missing full bar; got:\n%s", out)
	}
}

// TestTreeNonDirOperand: file-as-operand renders as single sized row,
// not header + duplicate child (PHASE_3.md § 4.5 step 2).
func TestTreeNonDirOperand(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "f.txt", Spec: model.RootSpec{
			Path: "/f.txt", Idx: 0, Dev: 1, Ino: 500, Blocks: 1024, Size: 500, Kind: model.KindFile,
		}},
	}
	batches := []model.ReducerInput{model.RootEntry{Spec: roots[0].Spec}}
	result := runReducer(t, reduce.ReducerOptions{RenderDepth: 1}, roots, batches)
	var buf bytes.Buffer
	if err := Tree(&buf, result, TreeOpts{UnitsMode: units.ModeBytes, Sort: SortOpts{Key: KeySize}, Depth: 3}, time.Now()); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	// Exactly one row mentioning /f.txt — should NOT appear as both an
	// operand row AND a child row.
	count := strings.Count(out, "/f.txt")
	if count != 1 {
		t.Errorf("non-dir operand /f.txt appeared %d times (want 1); got:\n%s", count, out)
	}
	// No branch glyphs for a single-leaf operand.
	if strings.Contains(out, "├──") || strings.Contains(out, "└──") {
		t.Errorf("non-dir operand should not have branch glyphs; got:\n%s", out)
	}
}

// TestTreeDepthBeyondTree: depth=10 byte-identical (after stripElapsed)
// to depth=3 when the fixture has only 2 levels.
func TestTreeDepthBeyondTree(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
	}
	batches := []model.ReducerInput{
		model.DirBatch{
			DirPath: "/r", DirDev: 1, DirIno: 100, RootIdx: 0, Depth: 0, Continued: false,
			Entries: []model.Entry{
				{Name: "f", Kind: model.KindFile, Dev: 1, Ino: 1, Bytes: 100},
			},
		},
	}
	// RenderDepth must be large enough to keep all leaves.
	result := runReducer(t, reduce.ReducerOptions{RenderDepth: 5}, roots, batches)

	var buf3, buf10 bytes.Buffer
	at := time.Now()
	if err := Tree(&buf3, result, TreeOpts{UnitsMode: units.ModeBytes, Sort: SortOpts{Key: KeySize}, Depth: 3}, at); err != nil {
		t.Fatal(err)
	}
	if err := Tree(&buf10, result, TreeOpts{UnitsMode: units.ModeBytes, Sort: SortOpts{Key: KeySize}, Depth: 10}, at); err != nil {
		t.Fatal(err)
	}
	a := stripElapsed(buf3.String())
	b := stripElapsed(buf10.String())
	if a != b {
		t.Errorf("depth=3 vs depth=10 differ:\n%s\nvs\n%s", a, b)
	}
}

// TestTreeTopN: --top truncates per-node.
func TestTreeTopN(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
	}
	batches := []model.ReducerInput{
		model.DirBatch{
			DirPath: "/r", DirDev: 1, DirIno: 100, RootIdx: 0, Depth: 0, Continued: false,
			Entries: []model.Entry{
				{Name: "a", Kind: model.KindFile, Dev: 1, Ino: 1, Bytes: 300},
				{Name: "b", Kind: model.KindFile, Dev: 1, Ino: 2, Bytes: 200},
				{Name: "c", Kind: model.KindFile, Dev: 1, Ino: 3, Bytes: 100},
			},
		},
	}
	result := runReducer(t, reduce.ReducerOptions{RenderDepth: 1}, roots, batches)
	var buf bytes.Buffer
	if err := Tree(&buf, result, TreeOpts{UnitsMode: units.ModeBytes, Sort: SortOpts{Key: KeySize}, TopN: 2, Depth: 3}, time.Now()); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	// Column order: <prefix>SIZE  NAME (PHASE_3.md § 4.5 / SPEC § 9.2).
	if !strings.Contains(out, "├── 300  a") || !strings.Contains(out, "└── 200  b") {
		t.Errorf("expected top-2 ['├── 300  a', '└── 200  b']; got:\n%s", out)
	}
	if strings.Contains(out, "  c\n") && strings.Contains(out, "100  c") {
		t.Errorf("top=2 should drop 'c'; got:\n%s", out)
	}
}

// TestStripElapsed verifies the regex helper removes elapsed-time tokens.
func TestStripElapsed(t *testing.T) {
	in := "41 B total · 3 files · 3 dirs · 0.42s\n"
	want := "41 B total · 3 files · 3 dirs\n"
	if got := stripElapsed(in); got != want {
		t.Errorf("stripElapsed: got %q, want %q", got, want)
	}
	// Idempotent (no token).
	in2 := "no time here\n"
	if got := stripElapsed(in2); got != in2 {
		t.Errorf("stripElapsed should be no-op for token-free input: %q", got)
	}
}
