//go:build linux && benchwalk && uring

package bench

import (
	"testing"

	"github.com/jafo/dude/internal/walk/linux"
	"github.com/jafo/dude/internal/walk/uring"
)

// BenchmarkWalkerUring measures the io_uring walker's per-WalkRoot
// cost against the same cached bench tree the stdlib/linux
// benchmarks use. The walker is wired with the linux walker as
// fallback (matching cmd/dude/walker_uring.go's production wiring).
//
// AIDEV-NOTE: Triple-tagged (linux && benchwalk && uring). The bench
// runs only when the operator passes all three tags:
//
//	go test -tags=benchwalk,uring -bench=BenchmarkWalker -benchmem ./bench/...
//
// Phase 5 M6 decision gate consumes these numbers — see PHASE_5.md
// § 5 M6 (Outcome A vs Outcome B).
func BenchmarkWalkerUring(b *testing.B) {
	root := benchTree(b)
	rs := buildRootSpec(b, root)
	w := uring.NewWalker(linux.NewWalker())
	benchWalker(b, w, rs)
}
