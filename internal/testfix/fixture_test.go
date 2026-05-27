//go:build linux

package testfix_test

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/jafo/dude/internal/model"
	"github.com/jafo/dude/internal/reduce"
	"github.com/jafo/dude/internal/testfix"
	"github.com/jafo/dude/internal/walk/stdlib"
)

var osLstat = os.Lstat
var modeSymlink = fs.ModeSymlink

func statBits(t *testing.T, path string) (uint64, uint64, int64, int64) {
	return testfix.StatBits(t, path)
}

// runDude is a tiny end-to-end harness: build fixture, run walker on each
// operand, drain to reducer, return Result. Mirrors the CLI wiring but
// without flags.
func runDude(t *testing.T, root string, operands []string, opts model.WalkOptions, ropts reduce.ReducerOptions) *reduce.Result {
	t.Helper()
	// Resolve operands to absolute paths under root.
	specs := make([]reduce.RootDescriptor, len(operands))
	for i, op := range operands {
		abs := op
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(root, abs)
		}
		spec := model.RootSpec{Path: abs, Idx: i}
		fi, err := osLstat(abs)
		if err != nil {
			t.Fatalf("lstat %s: %v", abs, err)
		}
		if fi.IsDir() {
			spec.Kind = model.KindDir
		} else {
			spec.Kind = model.KindFile
			if fi.Mode()&modeSymlink != 0 {
				spec.Kind = model.KindSymlink
			}
		}
		dev, ino, blocks, size := statBits(t, abs)
		spec.Dev = dev
		spec.Ino = ino
		spec.Blocks = blocks * 512 // RootSpec.Blocks is BYTES per types.go
		spec.Size = size
		specs[i] = reduce.RootDescriptor{Operand: op, Spec: spec}
	}

	sink := make(chan model.ReducerInput, 64)
	done := make(chan struct{})
	var (
		result *reduce.Result
		runErr error
	)
	go func() {
		defer close(done)
		r := reduce.New(ropts)
		result, runErr = r.Run(context.Background(), sink, specs)
	}()

	w := stdlib.NewWalker()
	for _, rd := range specs {
		if rd.Spec.Kind == model.KindDir {
			if err := w.WalkRoot(context.Background(), opts, rd.Spec, sink); err != nil {
				t.Fatalf("WalkRoot %s: %v", rd.Spec.Path, err)
			}
		} else {
			sink <- model.RootEntry{Spec: rd.Spec}
		}
	}
	close(sink)
	<-done
	if runErr != nil {
		t.Fatalf("reduce.Run: %v", runErr)
	}
	return result
}

// TestSmallFlatTree: simple fixture predicts and reduces to the same totals.
func TestSmallFlatTree(t *testing.T) {
	spec := testfix.NewSmallFlatTree()
	built := spec.Build(t)
	pred := built.Oracle.Predict([]string{built.Root}, testfix.ModeDisk)
	result := runDude(t, built.Root, []string{built.Root},
		model.WalkOptions{Workers: 1},
		reduce.ReducerOptions{RenderDepth: 1})

	if result.Totals.Bytes != pred.Totals.Bytes {
		t.Errorf("Totals.Bytes: actual=%d predicted=%d", result.Totals.Bytes, pred.Totals.Bytes)
	}
	if result.Totals.Files != pred.Totals.Files {
		t.Errorf("Totals.Files: actual=%d predicted=%d", result.Totals.Files, pred.Totals.Files)
	}
	if result.Totals.Dirs != pred.Totals.Dirs {
		t.Errorf("Totals.Dirs: actual=%d predicted=%d", result.Totals.Dirs, pred.Totals.Dirs)
	}
}

// TestHardlinkAcrossDirs: lex-min attribution matches the oracle. Asserts
// per-section AND per-direct-child-row Bytes/OwnBytes/Files agree with
// Oracle.Predict in both disk and apparent modes.
func TestHardlinkAcrossDirs(t *testing.T) {
	spec := testfix.NewHardlinkAcrossDirs()
	built := spec.Build(t)
	for _, mode := range []testfix.Mode{testfix.ModeDisk, testfix.ModeApparent} {
		pred := built.Oracle.Predict([]string{built.Root}, mode)
		result := runDude(t, built.Root, []string{built.Root},
			model.WalkOptions{Workers: 1, ApparentSize: mode == testfix.ModeApparent},
			reduce.ReducerOptions{RenderDepth: 1, ApparentSize: mode == testfix.ModeApparent})
		if result.Totals.Bytes != pred.Totals.Bytes {
			t.Errorf("mode=%v Totals.Bytes: actual=%d predicted=%d", mode, result.Totals.Bytes, pred.Totals.Bytes)
		}
		if result.Totals.Files != pred.Totals.Files {
			t.Errorf("mode=%v Totals.Files: actual=%d predicted=%d", mode, result.Totals.Files, pred.Totals.Files)
		}
		// Per-section: Bytes, OwnBytes, Files.
		s := pred.Sections[0]
		r := result.Roots[0]
		if r.Node.Bytes != s.Bytes {
			t.Errorf("mode=%v section.Bytes: actual=%d predicted=%d", mode, r.Node.Bytes, s.Bytes)
		}
		if r.Node.OwnBytes != s.OwnBytes {
			t.Errorf("mode=%v section.OwnBytes: actual=%d predicted=%d", mode, r.Node.OwnBytes, s.OwnBytes)
		}
		if r.Node.Files != s.Files {
			t.Errorf("mode=%v section.Files: actual=%d predicted=%d", mode, r.Node.Files, s.Files)
		}
		// Per-child-row: Bytes + OwnBytes + Files agree. Walk r.Node.Children
		// and match to predicted Rows by path.
		actualByPath := make(map[string]*model.DirNode, len(r.Node.Children))
		for _, c := range r.Node.Children {
			actualByPath[c.Path] = c
		}
		for _, row := range s.Rows {
			if row.Kind != testfix.KindDir {
				continue
			}
			c := actualByPath[row.Path]
			if c == nil {
				t.Errorf("mode=%v: predicted child %s missing from actual", mode, row.Path)
				continue
			}
			if c.Bytes != row.Bytes {
				t.Errorf("mode=%v %s: Bytes actual=%d predicted=%d", mode, row.Path, c.Bytes, row.Bytes)
			}
			if c.OwnBytes != row.OwnBytes {
				t.Errorf("mode=%v %s: OwnBytes actual=%d predicted=%d", mode, row.Path, c.OwnBytes, row.OwnBytes)
			}
			if c.Files != row.Files {
				t.Errorf("mode=%v %s: Files actual=%d predicted=%d", mode, row.Path, c.Files, row.Files)
			}
		}
	}
}

// TestOverlappingFileOperand: . SPEC.md
func TestOverlappingFileOperand(t *testing.T) {
	spec := testfix.NewOverlappingFileOperand()
	built := spec.Build(t)
	ops := []string{built.Root, filepath.Join(built.Root, "SPEC.md")}
	pred := built.Oracle.Predict(ops, testfix.ModeDisk)
	result := runDude(t, built.Root, ops,
		model.WalkOptions{Workers: 1},
		reduce.ReducerOptions{RenderDepth: 1})
	if result.Totals.Bytes != pred.Totals.Bytes {
		t.Errorf("Totals.Bytes: actual=%d predicted=%d", result.Totals.Bytes, pred.Totals.Bytes)
	}
	// Operand 1's root inode should be attributed to operand 0.
	if result.Roots[1].AttributedTo != 0 {
		t.Errorf("op[1].AttributedTo = %d; want 0", result.Roots[1].AttributedTo)
	}
}

// TestOverlappingDirOperands: /r /r/sub
func TestOverlappingDirOperands(t *testing.T) {
	spec := testfix.NewOverlappingDirOperands()
	built := spec.Build(t)
	ops := []string{built.Root, filepath.Join(built.Root, "sub")}
	pred := built.Oracle.Predict(ops, testfix.ModeDisk)
	result := runDude(t, built.Root, ops,
		model.WalkOptions{Workers: 1},
		reduce.ReducerOptions{RenderDepth: 1})
	if result.Totals.Bytes != pred.Totals.Bytes {
		t.Errorf("Totals.Bytes: actual=%d predicted=%d", result.Totals.Bytes, pred.Totals.Bytes)
	}
	// Operand 1 (the subdir) lost the dir-inode tiebreak to operand 0.
	if result.Roots[1].AttributedTo != 0 {
		t.Errorf("op[1].AttributedTo = %d; want 0 (subdir attributed to parent operand)", result.Roots[1].AttributedTo)
	}
}

// TestEmptyTree: just a root dir, no entries.
func TestEmptyTree(t *testing.T) {
	spec := testfix.NewEmptyTree()
	built := spec.Build(t)
	pred := built.Oracle.Predict([]string{built.Root}, testfix.ModeDisk)
	result := runDude(t, built.Root, []string{built.Root},
		model.WalkOptions{Workers: 1},
		reduce.ReducerOptions{RenderDepth: 1})
	if result.Totals.Files != 0 {
		t.Errorf("Files = %d; want 0", result.Totals.Files)
	}
	if result.Totals.Bytes != pred.Totals.Bytes {
		t.Errorf("Bytes: actual=%d predicted=%d", result.Totals.Bytes, pred.Totals.Bytes)
	}
}

// TestBigDirSplit: 9000 files in one dir; verify the reducer accounts
// every entry once across multiple Continued:true batches.
func TestBigDirSplit(t *testing.T) {
	spec := testfix.NewBigDirSplit()
	built := spec.Build(t)
	pred := built.Oracle.Predict([]string{built.Root}, testfix.ModeDisk)
	result := runDude(t, built.Root, []string{built.Root},
		model.WalkOptions{Workers: 1},
		reduce.ReducerOptions{RenderDepth: 1})
	if result.Totals.Files != pred.Totals.Files {
		t.Errorf("Totals.Files: actual=%d predicted=%d", result.Totals.Files, pred.Totals.Files)
	}
	if result.Totals.Files != 9000 {
		t.Errorf("Files=%d; want 9000 (regression: split-batch streaming dropped or duplicated rows)", result.Totals.Files)
	}
}

// TestUnreadableSubdir: chmod 0 subdir surfaces as PermDenied=1; the
// dir's row still appears with its pre-stat'd self-bytes.
func TestUnreadableSubdir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses chmod 0 — skip under euid=0")
	}
	spec := testfix.NewUnreadableSubdir()
	built := spec.Build(t)
	result := runDude(t, built.Root, []string{built.Root},
		model.WalkOptions{Workers: 1},
		reduce.ReducerOptions{RenderDepth: 1})
	if result.Totals.PermDenied != 1 {
		t.Errorf("PermDenied=%d; want 1", result.Totals.PermDenied)
	}
	// The locked subdir's DirNode should exist with self-bytes > 0 even
	// though its contents are inaccessible.
	var locked *model.DirNode
	for _, c := range result.Roots[0].Node.Children {
		if filepath.Base(c.Path) == "locked" {
			locked = c
			break
		}
	}
	if locked == nil {
		t.Fatal("locked subdir not present in result")
	}
	if locked.SelfBytes <= 0 {
		t.Errorf("locked.SelfBytes=%d; want > 0 (pre-stat'd from parent)", locked.SelfBytes)
	}
}

// TestSymlinkAsOperand: a symlink-as-operand in Phase 1 (no -L) accounts
// for its own link-inode bytes, not the target's.
func TestSymlinkAsOperand(t *testing.T) {
	spec := testfix.NewSymlinkAsOperand()
	built := spec.Build(t)
	op := filepath.Join(built.Root, "link")
	pred := built.Oracle.Predict([]string{op}, testfix.ModeDisk)
	result := runDude(t, built.Root, []string{op},
		model.WalkOptions{Workers: 1},
		reduce.ReducerOptions{RenderDepth: 1})
	if result.Totals.Bytes != pred.Totals.Bytes {
		t.Errorf("Bytes: actual=%d predicted=%d", result.Totals.Bytes, pred.Totals.Bytes)
	}
	if result.Roots[0].Spec.Kind != model.KindSymlink {
		t.Errorf("operand Kind=%v; want KindSymlink", result.Roots[0].Spec.Kind)
	}
}

// TestInTreeSymlinkNoFollow: walking /r emits two leaf rows; total
// equals their summed link/file inode bytes (no double-count).
func TestInTreeSymlinkNoFollow(t *testing.T) {
	spec := testfix.NewInTreeSymlinkNoFollow()
	built := spec.Build(t)
	pred := built.Oracle.Predict([]string{built.Root}, testfix.ModeDisk)
	result := runDude(t, built.Root, []string{built.Root},
		model.WalkOptions{Workers: 1},
		reduce.ReducerOptions{RenderDepth: 1})
	if result.Totals.Bytes != pred.Totals.Bytes {
		t.Errorf("Bytes: actual=%d predicted=%d", result.Totals.Bytes, pred.Totals.Bytes)
	}
	if result.Totals.Files != pred.Totals.Files {
		t.Errorf("Files: actual=%d predicted=%d (2 leaves expected: real file + symlink)",
			result.Totals.Files, pred.Totals.Files)
	}
}

// TestBrokenSymlinkInTree: without -L, the broken symlink is fine — its
// own link-inode bytes are accounted; OtherErrors stays 0.
func TestBrokenSymlinkInTree(t *testing.T) {
	spec := testfix.NewBrokenSymlinkInTree()
	built := spec.Build(t)
	pred := built.Oracle.Predict([]string{built.Root}, testfix.ModeDisk)
	result := runDude(t, built.Root, []string{built.Root},
		model.WalkOptions{Workers: 1},
		reduce.ReducerOptions{RenderDepth: 1})
	if result.Totals.Bytes != pred.Totals.Bytes {
		t.Errorf("Bytes: actual=%d predicted=%d", result.Totals.Bytes, pred.Totals.Bytes)
	}
	if result.Totals.OtherErrors != 0 {
		t.Errorf("OtherErrors=%d; want 0 (broken symlink without -L is not an error)", result.Totals.OtherErrors)
	}
}

// TestSymlinkToDirTrailingSlash: without -L, trailing-slash semantics
// land at the operand stage — Phase 1's CLI prepareOperand follows the
// symlink to its directory target and walks. We assert the underlying
// fixture builds correctly. End-to-end trailing-slash semantics ride on
// the cmd/dude e2e tests; here we just check the fixture is sane.
func TestSymlinkToDirTrailingSlash_FixtureSanity(t *testing.T) {
	spec := testfix.NewSymlinkToDirTrailingSlash()
	built := spec.Build(t)
	linkPath := filepath.Join(built.Root, "link")
	fi, err := os.Lstat(linkPath)
	if err != nil {
		t.Fatalf("lstat %s: %v", linkPath, err)
	}
	if fi.Mode()&modeSymlink == 0 {
		t.Errorf("expected symlink at %s, got mode=%v", linkPath, fi.Mode())
	}
}

// TestFifoSpecial: FIFO accounts at st_blocks*512 in disk mode (typically
// 0) and 0 in apparent mode.
func TestFifoSpecial(t *testing.T) {
	spec := testfix.NewFifoSpecial()
	built := spec.Build(t)
	for _, mode := range []testfix.Mode{testfix.ModeDisk, testfix.ModeApparent} {
		pred := built.Oracle.Predict([]string{built.Root}, mode)
		result := runDude(t, built.Root, []string{built.Root},
			model.WalkOptions{Workers: 1, ApparentSize: mode == testfix.ModeApparent},
			reduce.ReducerOptions{RenderDepth: 1, ApparentSize: mode == testfix.ModeApparent})
		if result.Totals.Bytes != pred.Totals.Bytes {
			t.Errorf("mode=%v Bytes: actual=%d predicted=%d", mode, result.Totals.Bytes, pred.Totals.Bytes)
		}
	}
}

// TestFileAsOperand: a file used as a root operand.
func TestFileAsOperand(t *testing.T) {
	spec := testfix.NewFileAsOperand()
	built := spec.Build(t)
	op := filepath.Join(built.Root, "f.txt")
	pred := built.Oracle.Predict([]string{op}, testfix.ModeDisk)
	result := runDude(t, built.Root, []string{op},
		model.WalkOptions{Workers: 1},
		reduce.ReducerOptions{RenderDepth: 1})
	if result.Totals.Bytes != pred.Totals.Bytes {
		t.Errorf("file-as-operand bytes: actual=%d predicted=%d", result.Totals.Bytes, pred.Totals.Bytes)
	}
	if result.Totals.Files != 1 {
		t.Errorf("Files = %d; want 1", result.Totals.Files)
	}
	if result.Roots[0].Spec.Kind != model.KindFile {
		t.Errorf("operand Kind = %v; want KindFile", result.Roots[0].Spec.Kind)
	}
}
