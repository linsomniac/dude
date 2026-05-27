package render

import (
	"testing"

	"github.com/jafo/dude/internal/model"
)

func mkdir(path string, idx int, bytes, files int64) *model.DirNode {
	return &model.DirNode{Path: path, RootIdx: idx, Bytes: bytes, Files: files}
}

func mkleaf(path string, parentIdx int, bytes, files int64) *model.LeafResult {
	return &model.LeafResult{FullPath: path, Bytes: bytes, Files: files, Parent: &model.DirNode{RootIdx: parentIdx}}
}

func TestSortByBytesDesc(t *testing.T) {
	rows := []Row{
		mkdir("/c", 0, 100, 0),
		mkdir("/a", 0, 300, 0),
		mkdir("/b", 0, 200, 0),
	}
	SortRows(rows, SortOpts{Key: KeySize})
	want := []string{"/a", "/b", "/c"}
	for i, r := range rows {
		if got := r.(*model.DirNode).Path; got != want[i] {
			t.Errorf("rows[%d] = %q; want %q", i, got, want[i])
		}
	}
}

func TestSortBytesTiebreakOnPath(t *testing.T) {
	rows := []Row{
		mkdir("/b", 0, 100, 0),
		mkdir("/a", 0, 100, 0),
	}
	SortRows(rows, SortOpts{Key: KeySize})
	// Same bytes → lex-asc on path → /a before /b.
	if rows[0].(*model.DirNode).Path != "/a" {
		t.Errorf("tiebreak: rows[0] = %q; want /a", rows[0].(*model.DirNode).Path)
	}
}

func TestSortBytesTiebreakOnRootIdx(t *testing.T) {
	rows := []Row{
		mkdir("/r", 2, 100, 0),
		mkdir("/r", 0, 100, 0),
		mkdir("/r", 1, 100, 0),
	}
	SortRows(rows, SortOpts{Key: KeySize})
	want := []int{0, 1, 2}
	for i, r := range rows {
		if got := r.(*model.DirNode).RootIdx; got != want[i] {
			t.Errorf("rows[%d] RootIdx = %d; want %d", i, got, want[i])
		}
	}
}

func TestSortReverseOnlyPrimary(t *testing.T) {
	// Reverse on size: bigger comes LAST. Tiebreaks stay ascending.
	rows := []Row{
		mkdir("/a", 0, 100, 0),
		mkdir("/b", 0, 200, 0),
		mkdir("/c", 0, 100, 0),
	}
	SortRows(rows, SortOpts{Key: KeySize, Reverse: true})
	// 100 bytes (asc): /a (lex) then /c; then 200: /b.
	want := []string{"/a", "/c", "/b"}
	for i, r := range rows {
		if got := r.(*model.DirNode).Path; got != want[i] {
			t.Errorf("reverse rows[%d] = %q; want %q", i, got, want[i])
		}
	}
}

func TestSortByName(t *testing.T) {
	rows := []Row{
		mkdir("/c", 0, 0, 0),
		mkdir("/a", 0, 0, 0),
		mkdir("/b", 0, 0, 0),
	}
	SortRows(rows, SortOpts{Key: KeyName})
	want := []string{"/a", "/b", "/c"}
	for i, r := range rows {
		if got := r.(*model.DirNode).Path; got != want[i] {
			t.Errorf("rows[%d] = %q; want %q", i, got, want[i])
		}
	}
}

func TestSortByCountDesc(t *testing.T) {
	rows := []Row{
		mkdir("/a", 0, 0, 5),
		mkdir("/b", 0, 0, 10),
		mkdir("/c", 0, 0, 3),
	}
	SortRows(rows, SortOpts{Key: KeyCount})
	want := []string{"/b", "/a", "/c"}
	for i, r := range rows {
		if got := r.(*model.DirNode).Path; got != want[i] {
			t.Errorf("rows[%d] = %q; want %q", i, got, want[i])
		}
	}
}

func TestSortMixedRowTypes(t *testing.T) {
	// A DirNode and a LeafResult — same canonical extraction.
	rows := []Row{
		mkleaf("/file", 0, 50, 1),
		mkdir("/dir", 0, 100, 0),
	}
	SortRows(rows, SortOpts{Key: KeySize})
	// Bytes: 100 first, then 50.
	if _, ok := rows[0].(*model.DirNode); !ok {
		t.Errorf("rows[0]: want *model.DirNode; got %T", rows[0])
	}
	if _, ok := rows[1].(*model.LeafResult); !ok {
		t.Errorf("rows[1]: want *model.LeafResult; got %T", rows[1])
	}
}

func TestDirectChildren(t *testing.T) {
	parent := &model.DirNode{Path: "/r", RootIdx: 0}
	c1 := mkdir("/r/c1", 0, 0, 0)
	c2 := mkdir("/r/c2", 0, 0, 0)
	parent.Children = []*model.DirNode{c1, c2}
	parent.Leaves = []*model.LeafResult{{FullPath: "/r/l1", Parent: parent}, {FullPath: "/r/l2", Parent: parent}}
	rows := DirectChildren(parent)
	if len(rows) != 4 {
		t.Fatalf("DirectChildren returned %d rows; want 4", len(rows))
	}
	if _, ok := rows[0].(*model.DirNode); !ok {
		t.Errorf("rows[0]: want *model.DirNode (children first); got %T", rows[0])
	}
}
