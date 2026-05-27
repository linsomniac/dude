package model

import "testing"

// TestReducerInputSatisfaction ensures both wire types satisfy the sealed
// interface so the reducer's single-channel design (SPEC § 6.3) compiles.
func TestReducerInputSatisfaction(t *testing.T) {
	var _ ReducerInput = DirBatch{}
	var _ ReducerInput = RootEntry{}
}

// TestErrCountsZeroValue locks in the zero-value semantics used by the walker
// (a freshly-emitted DirBatch has Errs == ErrCounts{}).
func TestErrCountsZeroValue(t *testing.T) {
	var c ErrCounts
	if c.PermDenied != 0 || c.NotFound != 0 || c.Other != 0 {
		t.Fatalf("zero-value ErrCounts not all zero: %+v", c)
	}
}
