//go:build linux && benchwalk && uring

package bench

import (
	"testing"

	"github.com/jafo/dude/internal/iouring"
	"github.com/jafo/dude/internal/walk/uring"
)

// BenchmarkWalkerUring measures the io_uring walker's per-WalkRoot
// cost against the same cached bench tree the stdlib/linux
// benchmarks use.
//
// AIDEV-NOTE: Codex M5 finding #1 — the bench MUST fail (not silently
// fall back) when the kernel doesn't support IORING_OP_STATX. If the
// runtime probe fails, this would otherwise produce a "uring
// benchmark" number that's actually the linux walker's performance,
// invalidating the M6 decision gate. Probe explicitly with b.Fatalf,
// and pass `nil` as the fallback walker so a future probe regression
// also fails immediately rather than silently fallback-walking.
//
// Triple-tagged (linux && benchwalk && uring). The bench runs only
// when the operator passes all three tags:
//
//	go test -tags=benchwalk,uring -bench=BenchmarkWalker -benchmem ./bench/...
//
// Phase 5 M6 decision gate consumes these numbers — see PHASE_5.md
// § 5 M6 (Outcome A vs Outcome B).
func BenchmarkWalkerUring(b *testing.B) {
	if !iouring.Probe() {
		b.Fatal("io_uring + IORING_OP_STATX unavailable on this host; bench would silently exercise the linux fallback and produce invalid numbers (PHASE_5.md M5 / M6)")
	}
	root := benchTree(b)
	rs := buildRootSpec(b, root)
	// nil fallback: any probe regression after the explicit check
	// above (impossible on the happy path) would panic instead of
	// silently exercising the linux walker.
	w := uring.NewWalker(nil)
	benchWalker(b, w, rs)
}
