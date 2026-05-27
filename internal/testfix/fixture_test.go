//go:build linux

package testfix_test

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jafo/dude/internal/histo"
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

// runBothModes invokes a per-mode subtest with each accounting mode set
// consistently on WalkOptions and ReducerOptions.
func runBothModes(t *testing.T, fn func(t *testing.T, mode testfix.Mode)) {
	t.Helper()
	for _, mode := range []testfix.Mode{testfix.ModeDisk, testfix.ModeApparent} {
		mode := mode
		name := "disk"
		if mode == testfix.ModeApparent {
			name = "apparent"
		}
		t.Run(name, func(t *testing.T) { fn(t, mode) })
	}
}

// TestBigDirSplit: ~9000 entries (files + empty subdirs) in one dir;
// verify the reducer accounts every entry once across multiple
// Continued:true batches in BOTH disk and apparent modes.
func TestBigDirSplit(t *testing.T) {
	spec := testfix.NewBigDirSplit()
	built := spec.Build(t)
	runBothModes(t, func(t *testing.T, mode testfix.Mode) {
		pred := built.Oracle.Predict([]string{built.Root}, mode)
		result := runDude(t, built.Root, []string{built.Root},
			model.WalkOptions{Workers: 1, ApparentSize: mode == testfix.ModeApparent},
			reduce.ReducerOptions{RenderDepth: 1, ApparentSize: mode == testfix.ModeApparent})
		if result.Totals.Files != pred.Totals.Files {
			t.Errorf("Totals.Files: actual=%d predicted=%d", result.Totals.Files, pred.Totals.Files)
		}
		if result.Totals.Bytes != pred.Totals.Bytes {
			t.Errorf("Totals.Bytes: actual=%d predicted=%d", result.Totals.Bytes, pred.Totals.Bytes)
		}
	})
}

// TestUnreadableSubdir: chmod 0 subdir surfaces as PermDenied=1; the
// dir's row still appears with its pre-stat'd self-bytes. Asserts full
// Oracle round-trip with MarkUnreadable-aware prediction.
func TestUnreadableSubdir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses chmod 0 — skip under euid=0")
	}
	spec := testfix.NewUnreadableSubdir()
	built := spec.Build(t)
	pred := built.Oracle.Predict([]string{built.Root}, testfix.ModeDisk)
	result := runDude(t, built.Root, []string{built.Root},
		model.WalkOptions{Workers: 1},
		reduce.ReducerOptions{RenderDepth: 1})
	if result.Totals.PermDenied != 1 {
		t.Errorf("PermDenied=%d; want 1", result.Totals.PermDenied)
	}
	if result.Totals.PermDenied != pred.Totals.SkippedUnreadable {
		t.Errorf("PermDenied=%d vs Oracle.SkippedUnreadable=%d (must agree)",
			result.Totals.PermDenied, pred.Totals.SkippedUnreadable)
	}
	if result.Totals.Files != pred.Totals.Files {
		t.Errorf("Files: actual=%d predicted=%d (only `ok/a` should be counted)",
			result.Totals.Files, pred.Totals.Files)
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
// for its own link-inode bytes, not the target's. Both disk and
// apparent modes are exercised because apparent (st_size = path-length)
// is the more discriminating check.
func TestSymlinkAsOperand(t *testing.T) {
	spec := testfix.NewSymlinkAsOperand()
	built := spec.Build(t)
	op := filepath.Join(built.Root, "link")
	runBothModes(t, func(t *testing.T, mode testfix.Mode) {
		pred := built.Oracle.Predict([]string{op}, mode)
		result := runDude(t, built.Root, []string{op},
			model.WalkOptions{Workers: 1, ApparentSize: mode == testfix.ModeApparent},
			reduce.ReducerOptions{RenderDepth: 1, ApparentSize: mode == testfix.ModeApparent})
		if result.Totals.Bytes != pred.Totals.Bytes {
			t.Errorf("Bytes: actual=%d predicted=%d", result.Totals.Bytes, pred.Totals.Bytes)
		}
		if result.Roots[0].Spec.Kind != model.KindSymlink {
			t.Errorf("operand Kind=%v; want KindSymlink", result.Roots[0].Spec.Kind)
		}
		// In apparent mode, the symlink's bytes equal its path-length
		// (`target` = 6 bytes), NOT the 100-byte target's content. Verify.
		if mode == testfix.ModeApparent && result.Totals.Bytes >= 100 {
			t.Errorf("apparent Bytes=%d looks like the target was followed (no-L should account link-path-length)", result.Totals.Bytes)
		}
	})
}

// TestInTreeSymlinkNoFollow: walking /r emits two leaf rows (real + link);
// total equals their summed link/file inode bytes (no double-count).
// Apparent mode is required to verify the symlink contributes path-length
// not target-content.
func TestInTreeSymlinkNoFollow(t *testing.T) {
	spec := testfix.NewInTreeSymlinkNoFollow()
	built := spec.Build(t)
	runBothModes(t, func(t *testing.T, mode testfix.Mode) {
		pred := built.Oracle.Predict([]string{built.Root}, mode)
		result := runDude(t, built.Root, []string{built.Root},
			model.WalkOptions{Workers: 1, ApparentSize: mode == testfix.ModeApparent},
			reduce.ReducerOptions{RenderDepth: 1, ApparentSize: mode == testfix.ModeApparent})
		if result.Totals.Bytes != pred.Totals.Bytes {
			t.Errorf("Bytes: actual=%d predicted=%d", result.Totals.Bytes, pred.Totals.Bytes)
		}
		if result.Totals.Files != pred.Totals.Files {
			t.Errorf("Files: actual=%d predicted=%d", result.Totals.Files, pred.Totals.Files)
		}
		if result.Totals.Files != 2 {
			t.Errorf("Files=%d; want 2 (real + link)", result.Totals.Files)
		}
	})
}

// TestBrokenSymlinkInTree: without -L, the broken symlink is fine — its
// own link-inode bytes are accounted; OtherErrors stays 0. Apparent mode
// is required so the link's path-length is visible (disk often shows 0
// blocks for short symlinks).
func TestBrokenSymlinkInTree(t *testing.T) {
	spec := testfix.NewBrokenSymlinkInTree()
	built := spec.Build(t)
	runBothModes(t, func(t *testing.T, mode testfix.Mode) {
		pred := built.Oracle.Predict([]string{built.Root}, mode)
		result := runDude(t, built.Root, []string{built.Root},
			model.WalkOptions{Workers: 1, ApparentSize: mode == testfix.ModeApparent},
			reduce.ReducerOptions{RenderDepth: 1, ApparentSize: mode == testfix.ModeApparent})
		if result.Totals.Bytes != pred.Totals.Bytes {
			t.Errorf("Bytes: actual=%d predicted=%d", result.Totals.Bytes, pred.Totals.Bytes)
		}
		if result.Totals.OtherErrors != 0 {
			t.Errorf("OtherErrors=%d; want 0 (broken symlink without -L is not an error)", result.Totals.OtherErrors)
		}
		// Both broken + real are present.
		if result.Totals.Files != 2 {
			t.Errorf("Files=%d; want 2 (broken + real)", result.Totals.Files)
		}
		// Apparent mode: the broken symlink contributes its path-length
		// (`definitely-does-not-exist` = 25 bytes), proving the link was
		// accounted, not dropped.
		if mode == testfix.ModeApparent {
			// real content (12 bytes) + link path length (25) = 37
			if result.Totals.Bytes < 25 {
				t.Errorf("apparent Bytes=%d; want >= 25 (link path-length proves broken symlink is accounted)", result.Totals.Bytes)
			}
		}
	})
}

// TestSymlinkToDirTrailingSlash_FixtureSanity: the testfix-level test
// just confirms the on-disk layout (the trailing-slash CLI semantics
// require prepareOperand and ride on cmd/dude/e2e_test.go's
// TestE2E_SymlinkToDirTrailingSlash).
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
	// Sanity-check the target dir actually contains both files.
	for _, f := range []string{"d/f1", "d/f2"} {
		if _, err := os.Stat(filepath.Join(built.Root, f)); err != nil {
			t.Errorf("missing target child %s: %v", f, err)
		}
	}
}

// TestFifoSpecial: FIFO accounts at st_blocks*512 in disk mode (typically
// 0) and 0 in apparent mode. Asserts the FIFO actually appears as
// KindSpecial in the result (not silently dropped).
func TestFifoSpecial(t *testing.T) {
	spec := testfix.NewFifoSpecial()
	built := spec.Build(t)
	runBothModes(t, func(t *testing.T, mode testfix.Mode) {
		pred := built.Oracle.Predict([]string{built.Root}, mode)
		result := runDude(t, built.Root, []string{built.Root},
			model.WalkOptions{Workers: 1, ApparentSize: mode == testfix.ModeApparent},
			reduce.ReducerOptions{RenderDepth: 1, ApparentSize: mode == testfix.ModeApparent})
		if result.Totals.Bytes != pred.Totals.Bytes {
			t.Errorf("Bytes: actual=%d predicted=%d", result.Totals.Bytes, pred.Totals.Bytes)
		}
		// Find the FIFO row by name + kind.
		var pipe *model.LeafResult
		for _, l := range result.Roots[0].Node.Leaves {
			if l.Name == "pipe" {
				pipe = l
				break
			}
		}
		if pipe == nil {
			t.Fatalf("FIFO `pipe` not present in result leaves (was it silently dropped?)")
		}
		if pipe.Kind != model.KindSpecial {
			t.Errorf("pipe.Kind=%v; want KindSpecial", pipe.Kind)
		}
		// Two leaves total: pipe + regular.
		if result.Totals.Files != 2 {
			t.Errorf("Files=%d; want 2 (pipe + regular)", result.Totals.Files)
		}
	})
}

// TestShallowOracleRoundTrip: runs --shallow oracle prediction against
// the actual reducer in both single-operand and overlapping-operand
// scenarios. The overlapping case exercises cross-operand inode
// attribution under shallow, which is the interaction most likely to
// expose reducer/oracle divergence in root-only totals (PHASE_2.md
// § 4.4.1 + § 4.11 — Oracle.Mode.Shallow contract).
func TestShallowOracleRoundTrip(t *testing.T) {
	scenarios := []struct {
		name     string
		spec     func() *testfix.Spec
		operands func(root string) []string
	}{
		{"SmallFlatTree-single",
			testfix.NewSmallFlatTree,
			func(r string) []string { return []string{r} }},
		{"OverlappingDirOperands-pair",
			testfix.NewOverlappingDirOperands,
			func(r string) []string { return []string{r, filepath.Join(r, "sub")} }},
	}
	for _, sc := range scenarios {
		sc := sc
		t.Run(sc.name, func(t *testing.T) {
			built := sc.spec().Build(t)
			ops := sc.operands(built.Root)
			for _, base := range []testfix.Mode{testfix.ModeDisk, testfix.ModeApparent} {
				base := base
				shallow := base.Shallow()
				modeName := "disk-shallow"
				if base == testfix.ModeApparent {
					modeName = "apparent-shallow"
				}
				t.Run(modeName, func(t *testing.T) {
					pred := built.Oracle.Predict(ops, shallow)
					result := runDude(t, built.Root, ops,
						model.WalkOptions{Workers: 1, ApparentSize: base == testfix.ModeApparent},
						reduce.ReducerOptions{RenderDepth: 1, ApparentSize: base == testfix.ModeApparent, Shallow: true})
					if result.Totals.Bytes != pred.Totals.Bytes {
						t.Errorf("Totals.Bytes: actual=%d predicted=%d", result.Totals.Bytes, pred.Totals.Bytes)
					}
					if result.Totals.Files != pred.Totals.Files {
						t.Errorf("Totals.Files: actual=%d predicted=%d", result.Totals.Files, pred.Totals.Files)
					}
					// Every operand's section: Bytes/OwnBytes/Files agree.
					if len(result.Roots) != len(pred.Sections) {
						t.Fatalf("Roots=%d Sections=%d (must agree)", len(result.Roots), len(pred.Sections))
					}
					for i := range result.Roots {
						ri := result.Roots[i]
						ps := pred.Sections[i]
						if ri.Node.Bytes != ri.Node.OwnBytes {
							t.Errorf("op[%d] shallow: Node.Bytes (%d) != OwnBytes (%d)",
								i, ri.Node.Bytes, ri.Node.OwnBytes)
						}
						if ri.Node.OwnBytes != ps.OwnBytes {
							t.Errorf("op[%d] OwnBytes: actual=%d predicted=%d",
								i, ri.Node.OwnBytes, ps.OwnBytes)
						}
						if ri.Node.Files != ri.Node.OwnFiles {
							t.Errorf("op[%d] shallow: Node.Files (%d) != OwnFiles (%d)",
								i, ri.Node.Files, ri.Node.OwnFiles)
						}
					}
				})
			}
		})
	}
}

// TestCountLinksOracleRoundTrip: under -l, the oracle predicts every
// sighting credited (no lex-attribution). Verifies against the reducer
// for both HardlinkAcrossDirs (Worked Example 1, in-tree hardlinks) and
// HardlinkAcrossRoots (cross-operand hardlinks).
func TestCountLinksOracleRoundTrip(t *testing.T) {
	scenarios := []struct {
		name     string
		spec     func() *testfix.Spec
		operands func(root string) []string
	}{
		{"HardlinkAcrossDirs",
			testfix.NewHardlinkAcrossDirs,
			func(r string) []string { return []string{r} }},
		{"HardlinkAcrossRoots",
			testfix.NewHardlinkAcrossRoots,
			func(r string) []string {
				return []string{filepath.Join(r, "alpha"), filepath.Join(r, "beta")}
			}},
	}
	for _, sc := range scenarios {
		sc := sc
		t.Run(sc.name, func(t *testing.T) {
			built := sc.spec().Build(t)
			ops := sc.operands(built.Root)
			for _, base := range []testfix.Mode{testfix.ModeDisk, testfix.ModeApparent} {
				base := base
				modeName := "disk-l"
				if base == testfix.ModeApparent {
					modeName = "apparent-l"
				}
				t.Run(modeName, func(t *testing.T) {
					mode := base.CountLinks()
					pred := built.Oracle.Predict(ops, mode)
					result := runDude(t, built.Root, ops,
						model.WalkOptions{Workers: 1, ApparentSize: base == testfix.ModeApparent},
						reduce.ReducerOptions{
							RenderDepth:  1,
							ApparentSize: base == testfix.ModeApparent,
							CountLinks:   true,
						})
					if result.Totals.Bytes != pred.Totals.Bytes {
						t.Errorf("Totals.Bytes: actual=%d predicted=%d", result.Totals.Bytes, pred.Totals.Bytes)
					}
					if result.Totals.Files != pred.Totals.Files {
						t.Errorf("Totals.Files: actual=%d predicted=%d", result.Totals.Files, pred.Totals.Files)
					}
					// Per-section: assert each operand's rolled-up Bytes
					// + Files match. Under -l, every sighting credits, so
					// sections shouldn't be 0 even if they'd lose lex-attr
					// in the default mode.
					if len(result.Roots) != len(pred.Sections) {
						t.Fatalf("Roots=%d Sections=%d", len(result.Roots), len(pred.Sections))
					}
					for i := range result.Roots {
						if result.Roots[i].Node.Bytes != pred.Sections[i].Bytes {
							t.Errorf("op[%d] Bytes: actual=%d predicted=%d",
								i, result.Roots[i].Node.Bytes, pred.Sections[i].Bytes)
						}
						if result.Roots[i].Node.Files != pred.Sections[i].Files {
							t.Errorf("op[%d] Files: actual=%d predicted=%d",
								i, result.Roots[i].Node.Files, pred.Sections[i].Files)
						}
					}
				})
			}
		})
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

// TestPredictWithHistoSize: oracle's size-histogram prediction matches
// the reducer when --histo=size is set (PHASE_3.md § 4.9 + § 4.2.2).
func TestPredictWithHistoSize(t *testing.T) {
	spec := testfix.NewSmallFlatTree()
	built := spec.Build(t)

	pred := built.Oracle.PredictWithHisto(
		[]string{built.Root},
		testfix.OracleOpts{Mode: testfix.ModeDisk, HistoSet: []string{"size"}},
	)
	if pred.Histo == nil || pred.Histo.Size == nil {
		t.Fatalf("PredictWithHisto returned no Size histogram: %+v", pred.Histo)
	}

	hs := &histo.Set{Size: &histo.Size{}}
	result := runDude(t, built.Root, []string{built.Root},
		model.WalkOptions{Workers: 1},
		reduce.ReducerOptions{RenderDepth: 1, Histo: hs})
	if result.Histo != hs {
		t.Fatalf("reducer didn't surface Histo on Result")
	}

	if pred.Histo.Size.Counts != hs.Size.Counts {
		t.Errorf("Size.Counts mismatch:\n predicted=%v\n actual=%v", pred.Histo.Size.Counts, hs.Size.Counts)
	}
	if pred.Histo.Size.Bytes != hs.Size.Bytes {
		t.Errorf("Size.Bytes mismatch:\n predicted=%v\n actual=%v", pred.Histo.Size.Bytes, hs.Size.Bytes)
	}
}

// TestPredictWithHistoCountConservation: under default dedup AND non-shallow,
// Σ size.count == totals.files for every fixture exercised here.
func TestPredictWithHistoCountConservation(t *testing.T) {
	specs := []func() *testfix.Spec{
		testfix.NewSmallFlatTree,
		testfix.NewHardlinkAcrossDirs,
		testfix.NewSparseAndZeroByte,
	}
	for _, sf := range specs {
		spec := sf()
		t.Run(spec.Name, func(t *testing.T) {
			built := spec.Build(t)
			hs := &histo.Set{Size: &histo.Size{}}
			result := runDude(t, built.Root, []string{built.Root},
				model.WalkOptions{Workers: 1},
				reduce.ReducerOptions{RenderDepth: 1, Histo: hs})
			var sum int64
			for _, c := range hs.Size.Counts {
				sum += c
			}
			if sum != result.Totals.Files {
				t.Errorf("count-conservation broken: Σ size.count=%d vs totals.files=%d", sum, result.Totals.Files)
			}
		})
	}
}

// TestPredictWithHistoRoundTripMatrix: comprehensive oracle vs reducer
// histogram round-trip across (fixture × histogram × -l × --shallow).
// Catches the codex M4 finding (shallow gate overcounting under
// overlapping operands).
func TestPredictWithHistoRoundTripMatrix(t *testing.T) {
	type fix struct {
		name     string
		spec     func() *testfix.Spec
		operands func(root string) []string
	}
	fixtures := []fix{
		{name: "SmallFlatTree", spec: testfix.NewSmallFlatTree,
			operands: func(r string) []string { return []string{r} }},
		{name: "HardlinkAcrossDirs", spec: testfix.NewHardlinkAcrossDirs,
			operands: func(r string) []string { return []string{r} }},
		{name: "OverlappingDirOperands", spec: testfix.NewOverlappingDirOperands,
			operands: func(r string) []string { return []string{r, filepath.Join(r, "sub")} }},
		{name: "HardlinkAcrossRoots", spec: testfix.NewHardlinkAcrossRoots,
			operands: func(r string) []string {
				return []string{filepath.Join(r, "alpha"), filepath.Join(r, "beta")}
			}},
	}
	type combo struct {
		name       string
		mode       testfix.Mode
		countLinks bool
		shallow    bool
	}
	combos := []combo{
		{"default", testfix.ModeDisk, false, false},
		{"countlinks", testfix.ModeDisk.CountLinks(), true, false},
		{"shallow", testfix.ModeDisk.Shallow(), false, true},
		{"countlinks+shallow", testfix.ModeDisk.CountLinks().Shallow(), true, true},
	}
	histoSets := [][]string{{"size"}, {"ext"}, {"tree"}, {"size", "ext", "tree"}}

	for _, fx := range fixtures {
		fx := fx
		for _, co := range combos {
			co := co
			for _, hs := range histoSets {
				hs := hs
				name := fx.name + "/" + co.name + "/" + strings.Join(hs, "-")
				t.Run(name, func(t *testing.T) {
					spec := fx.spec()
					built := spec.Build(t)
					operands := fx.operands(built.Root)

					pred := built.Oracle.PredictWithHisto(operands,
						testfix.OracleOpts{Mode: co.mode, HistoSet: hs})
					if pred.Histo == nil {
						t.Fatalf("PredictWithHisto returned nil Histo")
					}

					reducerHs := &histo.Set{}
					for _, id := range hs {
						switch id {
						case "size":
							reducerHs.Size = &histo.Size{}
						case "ext":
							reducerHs.Ext = &histo.Ext{}
						case "tree":
							reducerHs.Tree = &histo.Tree{}
						}
					}
					ropts := reduce.ReducerOptions{
						RenderDepth: 5,
						CountLinks:  co.countLinks,
						Shallow:     co.shallow,
						Histo:       reducerHs,
					}
					wopts := model.WalkOptions{Workers: 1}
					result := runDude(t, built.Root, operands, wopts, ropts)
					_ = result

					if pred.Histo.Size != nil && reducerHs.Size != nil {
						if pred.Histo.Size.Counts != reducerHs.Size.Counts {
							t.Errorf("Size.Counts mismatch:\n predicted=%v\n actual=%v",
								pred.Histo.Size.Counts, reducerHs.Size.Counts)
						}
						if pred.Histo.Size.Bytes != reducerHs.Size.Bytes {
							t.Errorf("Size.Bytes mismatch:\n predicted=%v\n actual=%v",
								pred.Histo.Size.Bytes, reducerHs.Size.Bytes)
						}
					}
					if pred.Histo.Ext != nil && reducerHs.Ext != nil {
						compareExt(t, pred.Histo.Ext, reducerHs.Ext)
					}
					if pred.Histo.Tree != nil && reducerHs.Tree != nil {
						if pred.Histo.Tree.DepthCounts != reducerHs.Tree.DepthCounts {
							t.Errorf("Tree.DepthCounts mismatch:\n predicted=%v\n actual=%v",
								pred.Histo.Tree.DepthCounts, reducerHs.Tree.DepthCounts)
						}
						if pred.Histo.Tree.FanoutBuckets != reducerHs.Tree.FanoutBuckets {
							t.Errorf("Tree.FanoutBuckets mismatch:\n predicted=%v\n actual=%v",
								pred.Histo.Tree.FanoutBuckets, reducerHs.Tree.FanoutBuckets)
						}
					}
				})
			}
		}
	}
}

// compareExt asserts the two Ext maps have identical entries (Count + Bytes
// per extension).
func compareExt(t *testing.T, want, got *histo.Ext) {
	t.Helper()
	if len(want.Stats) != len(got.Stats) {
		t.Errorf("Ext.Stats len: predicted=%d actual=%d\npred=%+v\nactual=%+v",
			len(want.Stats), len(got.Stats), want.Stats, got.Stats)
		return
	}
	for k, ws := range want.Stats {
		gs := got.Stats[k]
		if gs == nil {
			t.Errorf("Ext.Stats[%q]: predicted=%+v actual=missing", k, ws)
			continue
		}
		if ws.Count != gs.Count || ws.Bytes != gs.Bytes {
			t.Errorf("Ext.Stats[%q]: predicted=%+v actual=%+v", k, ws, gs)
		}
	}
}

// TestPredictBackwardCompat: plain Predict() still returns Histo == nil
// (PHASE_3.md § 4.9 API split).
func TestPredictBackwardCompat(t *testing.T) {
	spec := testfix.NewSmallFlatTree()
	built := spec.Build(t)
	pred := built.Oracle.Predict([]string{built.Root}, testfix.ModeDisk)
	if pred.Histo != nil {
		t.Errorf("Predict (without WithHisto) leaked Histo: %+v", pred.Histo)
	}
}
