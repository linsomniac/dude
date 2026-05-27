// Package reduce contains the single-owner Reducer that consumes DirBatch and
// RootEntry values and produces the result tree. Implements the two-phase
// model: Phase A streaming, Phase B lexical attribution, Phase C rollup.
// See SPEC.md § 6.5 and § 7.1.
package reduce
