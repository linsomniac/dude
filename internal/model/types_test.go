package model

import "testing"

// TestReducerInputSatisfaction ensures both wire types satisfy the sealed
// interface so the reducer's single-channel design (SPEC § 6.3) compiles.
func TestReducerInputSatisfaction(t *testing.T) {
	var _ ReducerInput = DirBatch{}
	var _ ReducerInput = RootEntry{}
}

func TestErrCountsZeroValue(t *testing.T) {
	var c ErrCounts
	if c.PermDenied != 0 || c.NotFound != 0 || c.Other != 0 {
		t.Fatalf("zero-value ErrCounts not all zero: %+v", c)
	}
	c.Add(ErrCounts{PermDenied: 2, NotFound: 1, Other: 3})
	if c != (ErrCounts{PermDenied: 2, NotFound: 1, Other: 3}) {
		t.Fatalf("Add did not accumulate as expected: %+v", c)
	}
	c.Add(ErrCounts{PermDenied: 5})
	if c.PermDenied != 7 {
		t.Fatalf("second Add: want PermDenied=7, got %d", c.PermDenied)
	}
}

func TestEntryKindString(t *testing.T) {
	cases := map[EntryKind]string{
		KindFile:      "file",
		KindDir:       "dir",
		KindSymlink:   "symlink",
		KindSpecial:   "special",
		EntryKind(99): "unknown",
	}
	for k, want := range cases {
		if got := k.String(); got != want {
			t.Errorf("EntryKind(%d).String() = %q; want %q", k, got, want)
		}
	}
}
