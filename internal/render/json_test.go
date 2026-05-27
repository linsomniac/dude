package render

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jafo/dude/internal/histo"
	"github.com/jafo/dude/internal/model"
	"github.com/jafo/dude/internal/reduce"
)

func TestJSONSchemaV1(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
	}
	batches := []model.ReducerInput{
		model.DirBatch{DirPath: "/r", DirDev: 1, DirIno: 100, DirBytes: 4096, RootIdx: 0, Depth: 0, Continued: false,
			Entries: []model.Entry{
				{Name: "a", Kind: model.KindFile, Dev: 1, Ino: 200, Bytes: 100},
			}},
	}
	result := runReducer(t, reduce.ReducerOptions{RenderDepth: 1}, roots, batches)

	var buf bytes.Buffer
	if err := JSON(&buf, result, []string{"/r"}, JSONOpts{Sort: SortOpts{Key: KeySize}}, time.Now()); err != nil {
		t.Fatal(err)
	}

	var doc map[string]any
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, buf.String())
	}
	if doc["schema"].(float64) != 1 {
		t.Errorf("schema = %v; want 1", doc["schema"])
	}
	totals := doc["totals"].(map[string]any)
	if totals["bytes"].(float64) != 4196 {
		t.Errorf("totals.bytes = %v; want 4196 (selfBytes 4096 + leaf 100)", totals["bytes"])
	}
	if totals["files"].(float64) != 1 {
		t.Errorf("totals.files = %v; want 1", totals["files"])
	}
	if totals["dirs"].(float64) != 1 {
		t.Errorf("totals.dirs = %v; want 1", totals["dirs"])
	}
	sections := doc["sections"].([]any)
	if len(sections) != 1 {
		t.Fatalf("want 1 section; got %d", len(sections))
	}
	s := sections[0].(map[string]any)
	if s["kind"] != "dir" || s["operand"] != "/r" {
		t.Errorf("section[0] = %+v; want kind=dir, operand=/r", s)
	}
	if _, hasAttr := s["attributed_to"]; hasAttr {
		t.Errorf("section[0]: attributed_to should be omitted when AttributedTo == -1; got %v", s["attributed_to"])
	}
	if _, hasInterrupted := doc["interrupted"]; !hasInterrupted {
		t.Errorf("interrupted field must always emit (even false)")
	}
}

func TestJSONAttributedTo(t *testing.T) {
	// dude . SPEC.md: root 1 attributed to root 0.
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
	if err := JSON(&buf, result, []string{".", "SPEC.md"}, JSONOpts{Sort: SortOpts{Key: KeySize}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	_ = json.Unmarshal(buf.Bytes(), &doc)
	sections := doc["sections"].([]any)
	if len(sections) != 2 {
		t.Fatalf("want 2 sections; got %d", len(sections))
	}
	s1 := sections[1].(map[string]any)
	if s1["attributed_to"] != "." {
		t.Errorf("section[1].attributed_to = %v; want \".\"", s1["attributed_to"])
	}
	if s1["bytes"].(float64) != 0 {
		t.Errorf("section[1].bytes = %v; want 0 (deduped away)", s1["bytes"])
	}
}

func TestJSONStripVolatile10xBitIdentity(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
	}
	batches := []model.ReducerInput{
		model.DirBatch{DirPath: "/r", DirDev: 1, DirIno: 100, DirBytes: 4096, RootIdx: 0, Depth: 0, Continued: false,
			Entries: []model.Entry{
				{Name: "a", Kind: model.KindFile, Dev: 1, Ino: 200, Bytes: 100},
				{Name: "b", Kind: model.KindFile, Dev: 1, Ino: 201, Bytes: 200},
			}},
	}

	var stripped [10][]byte
	for i := 0; i < 10; i++ {
		// Each iteration runs the reducer fresh; timestamps will differ.
		result := runReducer(t, reduce.ReducerOptions{RenderDepth: 1}, roots, batches)
		var buf bytes.Buffer
		if err := JSON(&buf, result, []string{"/r"}, JSONOpts{Sort: SortOpts{Key: KeySize}}, time.Now()); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
		// Sleep briefly so started_at differs in nanoseconds.
		time.Sleep(time.Millisecond)
		s, err := StripVolatile(buf.Bytes())
		if err != nil {
			t.Fatalf("StripVolatile run %d: %v", i, err)
		}
		stripped[i] = s
	}
	for i := 1; i < 10; i++ {
		if !bytes.Equal(stripped[0], stripped[i]) {
			t.Errorf("stable-subset run %d differs from run 0\n--- run 0 ---\n%s\n--- run %d ---\n%s",
				i, stripped[0], i, stripped[i])
		}
	}
}

func TestJSONStripVolatileRemovesFields(t *testing.T) {
	in := []byte(`{"schema":1,"started_at":"2026-05-26T10:00:00Z","elapsed_ms":42,"foo":"bar"}`)
	out, err := StripVolatile(in)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "started_at") {
		t.Errorf("started_at still present: %s", out)
	}
	if strings.Contains(string(out), "elapsed_ms") {
		t.Errorf("elapsed_ms still present: %s", out)
	}
	if !strings.Contains(string(out), `"foo": "bar"`) && !strings.Contains(string(out), `"foo":"bar"`) {
		t.Errorf("foo field stripped accidentally: %s", out)
	}
}

func TestJSONInterruptedField(t *testing.T) {
	roots := []reduce.RootDescriptor{
		{Operand: "/r", Spec: model.RootSpec{Path: "/r", Idx: 0, Dev: 1, Ino: 100, Kind: model.KindDir}},
	}
	// Empty batch list — sink closes immediately.
	result := runReducer(t, reduce.ReducerOptions{RenderDepth: 1}, roots, nil)

	var buf bytes.Buffer
	if err := JSON(&buf, result, []string{"/r"}, JSONOpts{Sort: SortOpts{Key: KeySize}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	_ = json.Unmarshal(buf.Bytes(), &doc)
	if doc["interrupted"].(bool) {
		t.Errorf("interrupted = true; want false (no cancellation)")
	}
}

// FuzzStripVolatile feeds arbitrary bytes into StripVolatile. The
// function must not panic; for valid JSON inputs the output must
// round-trip through json.Unmarshal. Required by SPEC § 11.3
// "Fuzzing (Phase 2+): formatter and JSON renderer".
func FuzzStripVolatile(f *testing.F) {
	// Seed with the actual schema-v1 envelope.
	f.Add([]byte(`{"schema":1,"roots":["/"],"started_at":"2026-01-01T00:00:00Z","elapsed_ms":42,"interrupted":false,"totals":{"bytes":0,"files":0,"dirs":0,"skipped_unreadable":0,"other_errors":0},"sections":[],"entries":[]}`))
	f.Add([]byte(`{}`))
	f.Add([]byte(`[]`))
	f.Add([]byte(`null`))
	f.Add([]byte(`"plain string"`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		got, err := StripVolatile(raw)
		if err != nil {
			// Errors are fine — the API contract allows them. Just
			// verify we didn't return garbage.
			if got != nil {
				t.Errorf("StripVolatile returned (%q, %v); want (nil, err)", got, err)
			}
			return
		}
		// On success the output must be valid JSON.
		var v any
		if uerr := json.Unmarshal(got, &v); uerr != nil {
			t.Errorf("StripVolatile output not valid JSON: %v\ninput:  %q\noutput: %q", uerr, raw, got)
		}
	})
}

// FuzzJSONRender exercises the production JSON renderer against
// fuzzed inputs covering the full schema-v1 surface: operand string,
// AttributedTo, error totals, child leaves, and leaf-root sections.
// Required by SPEC § 11.3 / PHASE_2.md § 4.15.
func FuzzJSONRender(f *testing.F) {
	// Seeds span the key code paths: empty root, multi-child, leaf-
	// root, attributed-to-another, error totals. Bit 0x8 toggles
	// histograms — at least one seed sets it so the histograms-present
	// path runs even under plain `go test` (without -fuzz).
	f.Add("/r", int64(0), int64(0), int64(0), int64(0), int64(0), int(-1), uint8(0))
	f.Add("/path with spaces/x", int64(100), int64(1), int64(1), int64(0), int64(0), int(-1), uint8(0))
	f.Add("\"quoted\"", int64(-1), int64(0), int64(0), int64(0), int64(0), int(-1), uint8(0))
	f.Add("\x00unicodeé", int64(1<<60), int64(1<<30), int64(50), int64(7), int64(3), int(-1), uint8(2))
	f.Add("/r", int64(100), int64(5), int64(2), int64(1), int64(0), int(0), uint8(3))    // attributed_to=0
	f.Add("/leaf", int64(42), int64(1), int64(0), int64(0), int64(0), int(-1), uint8(1)) // leaf root (kind=file)
	f.Add("/r", int64(2048), int64(3), int64(2), int64(0), int64(0), int(-1), uint8(8))  // histograms enabled
	f.Add("/r.txt", int64(500), int64(1), int64(1), int64(0), int64(0), int(-1), uint8(9))
	f.Fuzz(func(t *testing.T, operand string, bytesT, files, dirs, permErr, otherErr int64, attributedTo int, kindBits uint8) {
		// kindBits low byte: 0=dir, 1=file, 2=symlink, 3=special.
		kind := model.KindDir
		switch kindBits & 0x3 {
		case 1:
			kind = model.KindFile
		case 2:
			kind = model.KindSymlink
		case 3:
			kind = model.KindSpecial
		}
		node := &model.DirNode{
			Path: operand, RootIdx: 0,
			Bytes: bytesT, Files: files,
			OwnBytes: bytesT, OwnFiles: files,
		}
		// Add a couple of synthetic children/leaves on most seeds to
		// reach the section-entries rendering path. The basic "/r"
		// seed leaves them empty so the empty-section path is also
		// exercised.
		if files > 0 && kind == model.KindDir {
			leaf := &model.LeafResult{
				Name: "x", FullPath: operand + "/x", Kind: model.KindFile,
				Bytes: bytesT / 2, Files: 1, Parent: node,
			}
			node.Leaves = []*model.LeafResult{leaf}
		}
		if kind != model.KindDir {
			// Leaf-root section path: synthetic root with one leaf.
			leaf := &model.LeafResult{
				Name: operand, FullPath: operand, Kind: kind,
				Bytes: bytesT, Files: 1, Parent: node,
			}
			node.Leaves = []*model.LeafResult{leaf}
		}
		// Bound attributedTo so JSON's lookup doesn't panic.
		if attributedTo < -1 {
			attributedTo = -1
		}
		if attributedTo > 0 {
			attributedTo = -1
		}
		ri := &reduce.RootInfo{
			Operand:      operand,
			Spec:         model.RootSpec{Path: operand, Idx: 0, Kind: kind},
			Node:         node,
			AttributedTo: attributedTo,
		}
		result := &reduce.Result{
			Roots: []*reduce.RootInfo{ri},
			Totals: reduce.Totals{
				Bytes: bytesT, Files: files, Dirs: dirs,
				PermDenied: permErr, OtherErrors: otherErr,
			},
			Interrupted: kindBits&0x4 != 0, // hi-bit toggles interrupted
		}
		// Toggle histograms via kindBits bit 3: when set, populate a
		// non-empty *histo.Set so the JSON `histograms` field gets
		// exercised by the fuzz target. Without this, the M5 JSON
		// changes wouldn't be in the fuzz coverage (PHASE_3.md § 4.10).
		if kindBits&0x8 != 0 {
			hs := &histo.Set{Size: &histo.Size{}, Ext: &histo.Ext{}, Tree: &histo.Tree{}}
			hs.Size.AddFile(bytesT)
			hs.Ext.AddFile(operand, bytesT)
			hs.Tree.AddDir(int(dirs%64), int(files%200))
			result.Histo = hs
		}
		var buf bytes.Buffer
		err := JSON(&buf, result, []string{operand},
			JSONOpts{Sort: SortOpts{Key: KeySize}}, time.Time{})
		if err != nil {
			t.Errorf("JSON render error: %v", err)
			return
		}
		// Must parse as JSON.
		var doc map[string]any
		if uerr := json.Unmarshal(buf.Bytes(), &doc); uerr != nil {
			t.Errorf("JSON output not valid: %v\n%s", uerr, buf.String())
			return
		}
		if doc["schema"] != float64(1) {
			t.Errorf("schema = %v; want 1", doc["schema"])
		}
		// Must survive StripVolatile.
		stripped1, serr := StripVolatile(buf.Bytes())
		if serr != nil {
			t.Errorf("StripVolatile failed on JSON output: %v\n%s", serr, buf.String())
			return
		}
		// Render the same Result a second time and assert StripVolatile
		// equality — locks in the stable-subset invariant (SPEC § 9.4)
		// for histogram-bearing outputs too (PHASE_3.md § 4.10).
		var buf2 bytes.Buffer
		if err := JSON(&buf2, result, []string{operand},
			JSONOpts{Sort: SortOpts{Key: KeySize}}, time.Time{}); err != nil {
			t.Errorf("JSON re-render error: %v", err)
			return
		}
		stripped2, serr := StripVolatile(buf2.Bytes())
		if serr != nil {
			t.Errorf("StripVolatile failed on re-rendered output: %v", serr)
			return
		}
		if !bytes.Equal(stripped1, stripped2) {
			t.Errorf("stable subset not bit-identical across two renderings:\n#1: %s\n#2: %s", stripped1, stripped2)
		}
	})
}
