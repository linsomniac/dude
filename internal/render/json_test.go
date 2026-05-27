package render

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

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
