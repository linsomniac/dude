//go:build linux && benchwalk

// Package bench hosts opt-in throughput benchmarks for the walker
// implementations. NOT run by CI (the `benchwalk` build tag is
// required); run on a dedicated host per SPEC § 12.
//
// Usage:
//
//	go test -tags=benchwalk -bench=BenchmarkWalker -benchmem ./bench/...
//
// Tunables (env var):
//
//	BENCH_FILES       — total file count (default 10000)
//	BENCH_DIRS        — total dir count (default 500)
//	BENCH_FILE_BYTES  — bytes per file (default 4096)
//	BENCH_TMP         — fixture root (default $TMPDIR/dude-bench-tree)
//	BENCH_REGENERATE  — force regenerate fixture (default 0)
package bench

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"github.com/jafo/dude/internal/model"
	"github.com/jafo/dude/internal/walk"
	"github.com/jafo/dude/internal/walk/linux"
	"github.com/jafo/dude/internal/walk/stdlib"
)

// envIntOr reads the named env var and parses it as int; falls back
// to def.
func envIntOr(name string, def int) int {
	if v := os.Getenv(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// benchTree generates (or reuses) a tree at $BENCH_TMP. The tree's
// shape is recorded in a marker file; if the marker matches the
// requested parameters and BENCH_REGENERATE is unset, the existing
// tree is reused (saves ~5s per run).
func benchTree(b *testing.B) string {
	b.Helper()
	nf := envIntOr("BENCH_FILES", 10000)
	nd := envIntOr("BENCH_DIRS", 500)
	avg := envIntOr("BENCH_FILE_BYTES", 4096)

	root := os.Getenv("BENCH_TMP")
	if root == "" {
		root = filepath.Join(os.TempDir(), "dude-bench-tree")
	}
	marker := filepath.Join(root, ".dude-bench-marker")
	want := fmt.Sprintf("files=%d dirs=%d bytes=%d", nf, nd, avg)
	if existing, err := os.ReadFile(marker); err == nil && string(existing) == want && os.Getenv("BENCH_REGENERATE") == "" {
		return root
	}

	// Need to regenerate.
	if err := os.RemoveAll(root); err != nil {
		b.Fatalf("RemoveAll: %v", err)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		b.Fatalf("MkdirAll: %v", err)
	}

	// Create EXACTLY nd directories nested 2 levels deep, then write
	// EXACTLY nf files round-robin across them. The previous draft
	// (filesPerDir := nf / nd; files only in level-2 dirs) under-
	// counted by the integer-division remainder and missed level-1
	// dirs entirely; codex M5 finding 3.
	if nd < 1 {
		nd = 1
	}
	// Distribute level-1 dirs as ~ceil(sqrt(nd)) to keep both levels
	// non-trivial. dirsPerLevel * dirsPerLevel >= nd (approximately).
	dirsPerLevel := 1
	for dirsPerLevel*dirsPerLevel < nd {
		dirsPerLevel++
	}
	allDirs := make([]string, 0, nd)
	dirIdx := 0
outer:
	for i := 0; i < dirsPerLevel; i++ {
		level1 := filepath.Join(root, fmt.Sprintf("d%d", i))
		if err := os.Mkdir(level1, 0o755); err != nil {
			b.Fatalf("Mkdir: %v", err)
		}
		allDirs = append(allDirs, level1)
		dirIdx++
		if dirIdx >= nd {
			break outer
		}
		for j := 0; j < dirsPerLevel; j++ {
			level2 := filepath.Join(level1, fmt.Sprintf("d%d", j))
			if err := os.Mkdir(level2, 0o755); err != nil {
				b.Fatalf("Mkdir: %v", err)
			}
			allDirs = append(allDirs, level2)
			dirIdx++
			if dirIdx >= nd {
				break outer
			}
		}
	}

	// Round-robin nf files across all generated dirs (both level-1
	// and level-2).
	content := make([]byte, avg)
	for i := 0; i < nf; i++ {
		host := allDirs[i%len(allDirs)]
		p := filepath.Join(host, fmt.Sprintf("f%d", i))
		if err := os.WriteFile(p, content, 0o644); err != nil {
			b.Fatalf("WriteFile: %v", err)
		}
	}

	// Record `want` so subsequent benchmark runs with identical env
	// vars find the cache and reuse the tree. The actual dir count
	// can differ from `want` by up to dirsPerLevel-1 due to sqrt
	// rounding — log it to the bench output so the operator can see
	// what was generated.
	b.Logf("benchTree generated %d dirs (requested %d) and %d files at %s", len(allDirs), nd, nf, root)
	if err := os.WriteFile(marker, []byte(want), 0o644); err != nil {
		b.Fatalf("WriteFile marker: %v", err)
	}
	return root
}

// buildRootSpec stats the root and builds a model.RootSpec, mirroring
// the CLI's responsibility in main.go.
func buildRootSpec(b *testing.B, path string) model.RootSpec {
	b.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		b.Fatalf("Lstat root: %v", err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		b.Fatalf("root Sys() is not *syscall.Stat_t")
	}
	return model.RootSpec{
		Path:   path,
		Idx:    0,
		Dev:    uint64(st.Dev),
		Ino:    uint64(st.Ino),
		Blocks: int64(st.Blocks) * 512,
		Size:   fi.Size(),
		Kind:   model.KindDir,
	}
}

// benchWalker is the inner loop driving a single walker against the
// cached bench tree. b.ReportAllocs() surfaces per-iteration
// allocation profile (note: each iteration allocates the worker pool,
// the sink channel, a drain goroutine, and per-entry strings —
// absolute "zero allocs" is not achievable; the value is in the
// cross-walker delta).
func benchWalker(b *testing.B, w walk.Walker, rs model.RootSpec) {
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sink := make(chan model.ReducerInput, 1024)
		done := make(chan struct{})
		go func() {
			for range sink {
				// drain
			}
			close(done)
		}()
		if err := w.WalkRoot(context.Background(), model.WalkOptions{Workers: 0}, rs, sink); err != nil {
			b.Fatalf("WalkRoot: %v", err)
		}
		close(sink)
		<-done
	}
}

// BenchmarkWalkerStdlib measures the stdlib walker's per-WalkRoot
// cost against the cached bench tree.
func BenchmarkWalkerStdlib(b *testing.B) {
	root := benchTree(b)
	rs := buildRootSpec(b, root)
	w := stdlib.NewWalker()
	benchWalker(b, w, rs)
}

// BenchmarkWalkerLinux measures the linux walker's per-WalkRoot cost
// against the same cached bench tree.
func BenchmarkWalkerLinux(b *testing.B) {
	root := benchTree(b)
	rs := buildRootSpec(b, root)
	w := linux.NewWalker()
	benchWalker(b, w, rs)
}
