// Package testfix is the Phase 1 fixture generator: declarative Spec
// values are materialized on disk via Build, and a parallel Oracle
// computes the expected per-row + per-section + total bytes by hand —
// independently of the reducer — so cross-checks catch any divergence
// between the implementation and the SPEC § 6.5 attribution rules.
//
// AIDEV-NOTE: Oracle.Predict deliberately duplicates the SPEC § 6.5
// Phase B algorithm in pure code, so the two implementations diverge
// noisily if either is wrong (PHASE_1.md § 4.11).
package testfix

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"

	"github.com/jafo/dude/internal/histo"
)

// Mode picks between disk and apparent accounting modes for predictions.
//
// AIDEV-NOTE: bit-modifiers Shallow / CountLinks drive full per-section
// oracle predictions. Dereference is reserved as a bit (the oracle
// doesn't currently rewrite symlinks → targets); -L round-trip is
// covered by end-to-end CLI tests instead. OneFS / Excludes aren't bits
// here — those production behaviors are tested via the walker test seam
// + CLI integration tests (PHASE_2.md § 4.11).
type Mode int

const (
	ModeDisk Mode = iota
	ModeApparent
	// Shallow is OR'd into a Mode via the higher bits to request the
	// oracle's --shallow analogue (skip Phase C). Use Mode.IsShallow /
	// Mode.Base to introspect.
	modeShallowBit     Mode = 1 << 8
	modeCountLinksBit  Mode = 1 << 9
	modeDereferenceBit Mode = 1 << 10
)

// Shallow returns this mode with the shallow bit set.
func (m Mode) Shallow() Mode { return m | modeShallowBit }

// IsShallow reports whether the shallow modifier is set.
func (m Mode) IsShallow() bool { return m&modeShallowBit != 0 }

// CountLinks returns this mode with the -l (count-links) bit set.
func (m Mode) CountLinks() Mode { return m | modeCountLinksBit }

// IsCountLinks reports whether the count-links modifier is set.
func (m Mode) IsCountLinks() bool { return m&modeCountLinksBit != 0 }

// Dereference returns this mode with the -L (follow-symlinks) bit set.
func (m Mode) Dereference() Mode { return m | modeDereferenceBit }

// IsDereference reports whether the dereference modifier is set.
func (m Mode) IsDereference() bool { return m&modeDereferenceBit != 0 }

// Base returns the underlying disk/apparent mode without modifier bits.
func (m Mode) Base() Mode {
	return m &^ (modeShallowBit | modeCountLinksBit | modeDereferenceBit)
}

// Spec is the declarative description of an on-disk fixture.
type Spec struct {
	// Name is a human label included in test failure messages.
	Name string
	// Dirs are directories to create (in addition to any implicit parents
	// of Files/Links/Hard/Specials).
	Dirs []DirSpec
	// Files are regular files; bytes are written verbatim.
	Files []FileSpec
	// Links are symlinks pointing at Target (any string — the fixture
	// generator doesn't validate target existence).
	Links []LinkSpec
	// Hard is a hardlink group: every Path entry shares the inode of the
	// first Path, which is created as a regular file with Bytes.
	Hard []HardSpec
	// Specials are FIFOs (Phase 1 supports only FIFO; mkfifo is the
	// portable unix mechanism). Skip on platforms without mkfifo.
	Specials []SpecialSpec
	// PostBuild runs after every File/Link/Hard/Special is materialized
	// and after the oracle has been seeded from the on-disk walk. Used by
	// fixtures that need to mutate state in a way the declarative Spec
	// can't express (e.g., chmod 0 on a subdir). The hook must register
	// any t.Cleanup it needs (no implicit restore by testfix).
	//
	// AIDEV-NOTE: PostBuild runs AFTER the on-disk walk that populates
	// oracle.dirs, so chmod 0 on a subdir doesn't make the walker fail —
	// the dir is captured first. The actual EACCES is encountered by the
	// production walker invoked by the test.
	PostBuild func(t *testing.T, root string, oracle *Oracle)
}

// DirSpec creates an empty directory at Path (relative to fixture root).
type DirSpec struct {
	Path string
}

// FileSpec creates a regular file with Bytes contents.
type FileSpec struct {
	Path  string
	Bytes []byte
}

// LinkSpec creates a symlink at Path pointing at Target. Target is used
// verbatim (relative or absolute; not validated).
type LinkSpec struct {
	Path   string
	Target string
}

// HardSpec creates the first Path as a regular file with Bytes, then
// links every subsequent Path to that inode.
type HardSpec struct {
	Paths []string
	Bytes []byte
}

// SpecialSpec creates a FIFO at Path. The mode is fixed to 0o644.
type SpecialSpec struct {
	Path string
}

// Built is what Spec.Build returns: the absolute on-disk root and an
// Oracle ready for predict-vs-actual comparison.
type Built struct {
	Root   string
	Oracle *Oracle
}

// Build materializes the Spec under a fresh t.TempDir and returns the
// absolute root + an Oracle seeded with the per-entry metadata
// (FullPath, accounting bytes in both modes, inode). Caller is
// responsible for nothing — t.TempDir cleans up automatically.
func (s *Spec) Build(t *testing.T) Built {
	t.Helper()
	root := t.TempDir()

	// Materialize directories first so leaves have parents.
	for _, d := range s.Dirs {
		mustMkdirAll(t, filepath.Join(root, d.Path))
	}

	oracle := newOracle()

	for _, f := range s.Files {
		full := filepath.Join(root, f.Path)
		mustMkdirAll(t, filepath.Dir(full))
		if err := os.WriteFile(full, f.Bytes, 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
		oracle.addLeaf(full, KindFile, statLeaf(t, full))
	}

	for _, l := range s.Links {
		full := filepath.Join(root, l.Path)
		mustMkdirAll(t, filepath.Dir(full))
		if err := os.Symlink(l.Target, full); err != nil {
			t.Fatalf("symlink %s -> %s: %v", full, l.Target, err)
		}
		oracle.addLeaf(full, KindSymlink, statLeaf(t, full))
	}

	for _, h := range s.Hard {
		if len(h.Paths) == 0 {
			continue
		}
		base := filepath.Join(root, h.Paths[0])
		mustMkdirAll(t, filepath.Dir(base))
		if err := os.WriteFile(base, h.Bytes, 0o644); err != nil {
			t.Fatalf("write hardlink base %s: %v", base, err)
		}
		baseInfo := statLeaf(t, base)
		oracle.addLeaf(base, KindFile, baseInfo)
		for _, p := range h.Paths[1:] {
			alt := filepath.Join(root, p)
			mustMkdirAll(t, filepath.Dir(alt))
			if err := os.Link(base, alt); err != nil {
				t.Fatalf("hardlink %s -> %s: %v", alt, base, err)
			}
			// Same inode metadata — record under the alt path.
			oracle.addLeaf(alt, KindFile, baseInfo)
		}
	}

	for _, sp := range s.Specials {
		full := filepath.Join(root, sp.Path)
		mustMkdirAll(t, filepath.Dir(full))
		if err := syscall.Mkfifo(full, 0o644); err != nil {
			if isNotSupported(err) {
				t.Skipf("mkfifo not supported on this platform: %v", err)
			}
			t.Fatalf("mkfifo %s: %v", full, err)
		}
		oracle.addLeaf(full, KindSpecial, statLeaf(t, full))
	}

	// Walk root to discover every dir (explicit + implicit) so the
	// oracle's section roll-up has all the self-bytes.
	if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			oracle.addDir(path, statDir(t, path))
		}
		return nil
	}); err != nil {
		t.Fatalf("walk fixture: %v", err)
	}

	if s.PostBuild != nil {
		s.PostBuild(t, root, oracle)
	}

	return Built{Root: root, Oracle: oracle}
}

// ExpectedScenario is the oracle's per-scenario prediction.
type ExpectedScenario struct {
	Sections []ExpectedSection
	Totals   ExpectedTotals
	// Histo is populated only by PredictWithHisto when opts.HistoSet has
	// entries (PHASE_3.md § 4.9). Nil for plain Predict() callers.
	Histo *PredictedHisto
}

// PredictedHisto mirrors reducer.Result.Histo. Each field non-nil iff the
// corresponding histogram was requested via OracleOpts.HistoSet.
type PredictedHisto struct {
	Size *histo.Size
	Ext  *histo.Ext
	Tree *histo.Tree
}

// OracleOpts carries non-boolean prediction state. For boolean toggles
// (Shallow/CountLinks/Dereference/OneFS), use Mode bit modifiers; for
// histogram-set state, use this struct (PHASE_3.md § 4.9).
//
// AIDEV-NOTE: --tree, --depth, --bars do NOT need oracle state — they
// affect text rendering only, not the predicted accounting tree.
type OracleOpts struct {
	Mode     Mode
	HistoSet []string // subset of {"size", "ext", "tree"}; empty = no histogram
}

// ExpectedSection mirrors a render.jsonSection / a flat section, with the
// types testfix-local so testfix doesn't import render.
type ExpectedSection struct {
	Operand      string
	Path         string
	Kind         string
	Bytes        int64
	Files        int64
	OwnBytes     int64
	AttributedTo string // operand string of winner, or "" if -1
	Rows         []ExpectedRow
}

// ExpectedRow is one direct-child entry of a section, post-sort.
type ExpectedRow struct {
	Path     string
	Kind     string
	Bytes    int64
	Files    int64
	OwnBytes int64
}

// ExpectedTotals mirrors the JSON totals object.
type ExpectedTotals struct {
	Bytes             int64
	Files             int64
	Dirs              int64
	SkippedUnreadable int64
	OtherErrors       int64
}

// Kind constants — local aliases so test code doesn't import model just
// for these.
const (
	KindFile    = "file"
	KindDir     = "dir"
	KindSymlink = "symlink"
	KindSpecial = "special"
)

// Oracle precomputes per-operand expectations independently of the
// reducer.
type Oracle struct {
	// leaves is keyed by absolute path. For hardlinks, multiple paths
	// share the same metadata pointer (same dev+ino).
	leaves map[string]*leafEntry
	// dirs is keyed by absolute path.
	dirs map[string]*dirEntry
	// unreadable tracks directories the test marked inaccessible via
	// MarkUnreadable; each contributes 1 to ExpectedTotals.SkippedUnreadable
	// when Predict encounters it.
	unreadable map[string]struct{}
}

type leafEntry struct {
	Path string
	Kind string
	Dev  uint64
	Ino  uint64
	Disk int64 // st_blocks * 512
	Size int64 // st_size
}

type dirEntry struct {
	Path string
	Dev  uint64
	Ino  uint64
	Disk int64 // st_blocks * 512
}

func newOracle() *Oracle {
	return &Oracle{
		leaves: make(map[string]*leafEntry),
		dirs:   make(map[string]*dirEntry),
	}
}

func (o *Oracle) addLeaf(path, kind string, info leafInfo) {
	o.leaves[path] = &leafEntry{
		Path: path,
		Kind: kind,
		Dev:  info.Dev,
		Ino:  info.Ino,
		Disk: info.Blocks * 512,
		Size: info.Size,
	}
}

func (o *Oracle) addDir(path string, info dirInfo) {
	o.dirs[path] = &dirEntry{
		Path: path,
		Dev:  info.Dev,
		Ino:  info.Ino,
		Disk: info.Blocks * 512,
	}
}

// MarkUnreadable annotates `path` as an inaccessible directory (chmod 0
// or analogous). Predict drops every leaf/dir strictly under `path` from
// its prediction (production's walker fails to enumerate them) and bumps
// expectedPermDenied so callers can assert Totals.PermDenied. The
// directory `path` itself stays in oracle.dirs — its self-bytes are
// pre-stat'd from the parent's enumeration (SPEC § 6.2 step 1 EACCES
// branch), so the row still appears with non-zero SelfBytes.
//
// AIDEV-NOTE: PostBuild calls this AFTER Build's filepath.WalkDir has
// already seeded everything; MarkUnreadable just prunes. The chmod 0
// itself happens in the PostBuild callback (separate from the oracle).
func (o *Oracle) MarkUnreadable(path string) {
	if o.unreadable == nil {
		o.unreadable = make(map[string]struct{})
	}
	o.unreadable[path] = struct{}{}
	// Prune any leaves or dirs under (but not including) `path`.
	prefix := path + string(filepath.Separator)
	for lp := range o.leaves {
		if strings.HasPrefix(lp, prefix) {
			delete(o.leaves, lp)
		}
	}
	for dp := range o.dirs {
		if strings.HasPrefix(dp, prefix) {
			delete(o.dirs, dp)
		}
	}
}

// Predict returns the expected scenario for `dude <operands>` in mode.
// Computes per-leaf and per-dir lex-(path, RootIdx) attribution by
// hand, then rolls each section up post-order.
func (o *Oracle) Predict(operands []string, mode Mode) *ExpectedScenario {
	// 1. Resolve operand strings to absolute paths and stat-based kinds.
	type opCtx struct {
		Operand string
		Path    string
		Kind    string
	}
	opCtxs := make([]opCtx, len(operands))
	for i, op := range operands {
		abs, err := filepath.Abs(op)
		if err != nil {
			panic(fmt.Sprintf("oracle: Abs(%q): %v", op, err))
		}
		abs = filepath.Clean(abs)
		k := KindDir
		if _, isDir := o.dirs[abs]; !isDir {
			if l, ok := o.leaves[abs]; ok {
				k = l.Kind
			}
		}
		opCtxs[i] = opCtx{Operand: op, Path: abs, Kind: k}
	}

	// 2. For each operand, simulate a walk: produce a set of dir-paths
	// reachable from this operand and the set of leaves reachable.
	dirSightings := make(map[string][]sighting) // key: dirPath; value: sightings (one per operand that walks it)
	leafSightings := make(map[string][]sighting)

	// For dir roots, walk subtree. For non-dir roots, just record the leaf.
	for i, oc := range opCtxs {
		if oc.Kind != KindDir {
			leafSightings[oc.Path] = append(leafSightings[oc.Path], sighting{opIdx: i, path: oc.Path})
			continue
		}
		// Walk all dirs under oc.Path that appear in o.dirs.
		for dp := range o.dirs {
			if isUnder(dp, oc.Path) {
				dirSightings[dp] = append(dirSightings[dp], sighting{opIdx: i, path: dp})
			}
		}
		// Walk all leaves under oc.Path.
		for lp := range o.leaves {
			if isUnder(lp, oc.Path) {
				leafSightings[lp] = append(leafSightings[lp], sighting{opIdx: i, path: lp})
			}
		}
	}

	// 3. For each dir-inode, find the lex-min owner sighting.
	// Group by (dev, ino).
	dirInodeOwners := make(map[devIno]sighting)   // key: (dev,ino); value: lex-min sighting
	dirInodeAllPaths := make(map[devIno][]string) // for hard-linked dirs (unlikely)
	for path, sights := range dirSightings {
		di := devIno{o.dirs[path].Dev, o.dirs[path].Ino}
		dirInodeAllPaths[di] = append(dirInodeAllPaths[di], path)
		for _, s := range sights {
			cur, ok := dirInodeOwners[di]
			if !ok || sLess(s.path, s.opIdx, cur.path, cur.opIdx) {
				dirInodeOwners[di] = s
			}
		}
	}

	// 4. For each leaf-inode (same path may share inode across operands /
	// hardlinks), find lex-min owner sighting.
	leafInodeOwners := make(map[devIno]sighting)
	leafInodeBytes := make(map[devIno]int64)
	for path, sights := range leafSightings {
		l := o.leaves[path]
		di := devIno{l.Dev, l.Ino}
		leafInodeBytes[di] = leafBytesOf(l, mode)
		for _, s := range sights {
			cur, ok := leafInodeOwners[di]
			if !ok || sLess(s.path, s.opIdx, cur.path, cur.opIdx) {
				leafInodeOwners[di] = s
			}
		}
	}

	// 5. Determine each section's OwnBytes, OwnFiles, and AttributedTo.
	type rowMeta struct {
		Path     string
		Kind     string
		Bytes    int64
		Files    int64
		OwnBytes int64
	}
	type sectionStat struct {
		OwnBytes     int64
		OwnFiles     int64
		AttributedTo string
		ChildDirs    map[string]int64 // direct child dir path → rolled bytes (computed later)
		ChildLeaves  map[string]rowMeta
		// All dirs/leaves reachable from this section's operand, for rollup.
		DirsInSection   []string
		LeavesInSection []string
	}
	sectionStats := make([]sectionStat, len(opCtxs))
	for i := range sectionStats {
		sectionStats[i].ChildDirs = make(map[string]int64)
		sectionStats[i].ChildLeaves = make(map[string]rowMeta)
	}

	// Walk dirSightings and leafSightings again to attribute.
	// Under --count-links (Mode.IsCountLinks()), every sighting gets
	// full bytes — no lex-attribution. Otherwise the lex-min sighting
	// owns.
	for path, sights := range dirSightings {
		l := o.dirs[path]
		di := devIno{l.Dev, l.Ino}
		ownerSighting := dirInodeOwners[di]
		ownerSelf := dirSelfBytesOf(l, mode)
		for _, s := range sights {
			if mode.IsCountLinks() {
				// Every sighting credits self-bytes.
				sectionStats[s.opIdx].OwnBytes += ownerSelf
			} else if s.opIdx == ownerSighting.opIdx {
				// This operand owns this dir-inode's self-bytes.
				if s.path == ownerSighting.path {
					// (For hard-linked dirs we'd need the path tiebreak,
					// but dir hardlinks don't exist in practice.)
					sectionStats[s.opIdx].OwnBytes += ownerSelf
				}
			}
			sectionStats[s.opIdx].DirsInSection = append(sectionStats[s.opIdx].DirsInSection, path)
		}
	}
	for path, sights := range leafSightings {
		l := o.leaves[path]
		di := devIno{l.Dev, l.Ino}
		ownerSighting := leafInodeOwners[di]
		bytes := leafBytesOf(l, mode)
		for _, s := range sights {
			isOwner := mode.IsCountLinks() ||
				(s.opIdx == ownerSighting.opIdx && s.path == ownerSighting.path)
			rowBytes := int64(0)
			rowFiles := int64(0)
			if isOwner {
				rowBytes = bytes
				rowFiles = 1
				sectionStats[s.opIdx].OwnBytes += bytes
				sectionStats[s.opIdx].OwnFiles++
			}
			// Record the row for the section it belongs to.
			// For dir-operand sections, leaves attach to their direct dir
			// parent (if that dir is the operand root, attach as direct
			// child; else they roll up into a child dir). Phase 1 flat
			// output only shows depth-1 children of the operand root.
			oc := opCtxs[s.opIdx]
			if oc.Kind == KindDir {
				// Determine which "direct child of the operand root"
				// owns this leaf: if leaf is directly in the operand
				// dir, it's a direct leaf row. Otherwise it's under
				// some subdir.
				parent := filepath.Dir(path)
				if parent == oc.Path {
					sectionStats[s.opIdx].ChildLeaves[path] = rowMeta{
						Path: path, Kind: l.Kind, Bytes: rowBytes, Files: rowFiles, OwnBytes: rowBytes,
					}
				}
			} else {
				// Non-dir operand: the leaf IS the section.
				sectionStats[s.opIdx].ChildLeaves[path] = rowMeta{
					Path: path, Kind: l.Kind, Bytes: rowBytes, Files: rowFiles, OwnBytes: rowBytes,
				}
			}
			sectionStats[s.opIdx].LeavesInSection = append(sectionStats[s.opIdx].LeavesInSection, path)
		}
	}

	// 6. Compute section rollups (Bytes + Files for the section as a whole).
	totalBytes := int64(0)
	totalFiles := int64(0)
	totalDirs := int64(0)

	// To compute rollup, sum: for every dir in DirsInSection, the
	// SelfBytes attributed to this operand; for every leaf, the Bytes
	// attributed.
	for i, ss := range sectionStats {
		bytes := int64(0)
		files := int64(0)

		// Dirs that this operand owns. Under -l every sighting credits;
		// otherwise only the lex-min owner does.
		dirsOwned := make(map[string]bool)
		for _, dpath := range ss.DirsInSection {
			di := devIno{o.dirs[dpath].Dev, o.dirs[dpath].Ino}
			ownerSighting := dirInodeOwners[di]
			isOwner := mode.IsCountLinks() ||
				(ownerSighting.opIdx == i && ownerSighting.path == dpath)
			if isOwner {
				dirsOwned[dpath] = true
				bytes += dirSelfBytesOf(o.dirs[dpath], mode)
			}
		}
		// Leaves that this operand owns (same rule).
		for _, lpath := range ss.LeavesInSection {
			di := devIno{o.leaves[lpath].Dev, o.leaves[lpath].Ino}
			ownerSighting := leafInodeOwners[di]
			isOwner := mode.IsCountLinks() ||
				(ownerSighting.opIdx == i && ownerSighting.path == lpath)
			if isOwner {
				bytes += leafBytesOf(o.leaves[lpath], mode)
				files++
			}
		}
		sectionStats[i].OwnBytes = bytes // we'll repurpose OwnBytes here as section Bytes — see below
		_ = ss                           // shadowed
		sectionStats[i].OwnFiles = files
		if mode.IsShallow() {
			// Shallow totals: Σ root.OwnBytes / OwnFiles (PHASE_2.md
			// § 4.4.1). For dir operands, that's root self + direct
			// child leaves owned. For non-dir (leaf) operands, it's the
			// leaf's bytes if owned.
			oc := opCtxs[i]
			var rootBytes, rootFiles int64
			if oc.Kind == KindDir {
				rootBytes = dirOwnBytes(o, oc.Path, i, dirInodeOwners, leafInodeOwners, mode)
				rootFiles = dirOwnFiles(o, oc.Path, i, leafInodeOwners, mode)
			} else if l, ok := o.leaves[oc.Path]; ok {
				di := devIno{l.Dev, l.Ino}
				owner := leafInodeOwners[di]
				if owner.opIdx == i && owner.path == oc.Path {
					rootBytes = leafBytesOf(l, mode)
					rootFiles = 1
				}
			}
			totalBytes += rootBytes
			totalFiles += rootFiles
		} else {
			totalBytes += bytes
			totalFiles += files
		}

		// Dir count: dirs in this section's DirsInSection that this
		// operand owns. But the run-wide dir count counts each walked dir
		// once. Approximation for Phase 1: count distinct dirs in
		// DirsInSection (de-duped via per-walk sighting model).
	}

	// Total dirs: count each dir that's reachable via at least one
	// walked operand, ONCE per walk (i.e. sum of sightings).
	for _, sights := range dirSightings {
		totalDirs += int64(len(sights))
	}

	// 7. Build sections.
	sections := make([]ExpectedSection, len(opCtxs))
	for i, oc := range opCtxs {
		ss := sectionStats[i]

		var (
			sectionBytes    int64
			sectionOwnBytes int64
			sectionFiles    int64
		)
		if oc.Kind == KindDir {
			if mode.IsShallow() {
				// Shallow: skip rollup. Section bytes = root's OwnBytes
				// (self + direct-child leaves under this operand). Files
				// = leaf-count of direct-child leaves owned by this
				// operand. Matches PHASE_2.md § 4.4.1.
				sectionBytes = dirOwnBytes(o, oc.Path, i, dirInodeOwners, leafInodeOwners, mode)
				sectionOwnBytes = sectionBytes
				sectionFiles = dirOwnFiles(o, oc.Path, i, leafInodeOwners, mode)
			} else {
				sectionBytes, sectionFiles = rollupSubtree(o, oc.Path, i, dirInodeOwners, leafInodeOwners, mode)
				sectionOwnBytes = dirOwnBytes(o, oc.Path, i, dirInodeOwners, leafInodeOwners, mode)
			}
		} else {
			// Non-dir operand: a single LeafResult. The leaf's Bytes
			// equals the section's Bytes and OwnBytes; section.Files
			// is 1 if this operand owns the leaf-inode, 0 otherwise.
			if l, ok := o.leaves[oc.Path]; ok {
				di := devIno{l.Dev, l.Ino}
				owner := leafInodeOwners[di]
				if owner.opIdx == i && owner.path == oc.Path {
					b := leafBytesOf(l, mode)
					sectionBytes = b
					sectionOwnBytes = b
					sectionFiles = 1
				}
			}
		}

		// Find children: for dir operand, direct-child dirs that the
		// reducer would render (any dir whose parent == operand path).
		var childDirs []ExpectedRow
		if oc.Kind == KindDir {
			for dpath := range o.dirs {
				if filepath.Dir(dpath) == oc.Path && dpath != oc.Path {
					var childBytes, childFiles int64
					childOwn := dirOwnBytes(o, dpath, i, dirInodeOwners, leafInodeOwners, mode)
					if mode.IsShallow() {
						// Shallow: each child dir-row shows only its
						// OwnBytes / OwnFiles (no rollup).
						childBytes = childOwn
						childFiles = dirOwnFiles(o, dpath, i, leafInodeOwners, mode)
					} else {
						childBytes, childFiles = rollupSubtree(o, dpath, i, dirInodeOwners, leafInodeOwners, mode)
					}
					childDirs = append(childDirs, ExpectedRow{
						Path: dpath, Kind: KindDir,
						Bytes: childBytes, Files: childFiles, OwnBytes: childOwn,
					})
				}
			}
		}
		var childLeaves []ExpectedRow
		for _, rm := range ss.ChildLeaves {
			childLeaves = append(childLeaves, ExpectedRow(rm))
		}

		rows := append(childDirs, childLeaves...)
		// Sort: bytes desc, then path asc.
		sort.SliceStable(rows, func(a, b int) bool {
			if rows[a].Bytes != rows[b].Bytes {
				return rows[a].Bytes > rows[b].Bytes
			}
			return rows[a].Path < rows[b].Path
		})

		// AttributedTo: lex-min owner of this operand's root inode.
		var attributedTo string
		switch oc.Kind {
		case KindDir:
			if l, ok := o.dirs[oc.Path]; ok {
				di := devIno{l.Dev, l.Ino}
				owner := dirInodeOwners[di]
				if owner.opIdx != i {
					attributedTo = operands[owner.opIdx]
				}
			}
		case KindFile, KindSymlink, KindSpecial:
			if l, ok := o.leaves[oc.Path]; ok {
				di := devIno{l.Dev, l.Ino}
				owner := leafInodeOwners[di]
				if owner.opIdx != i {
					attributedTo = operands[owner.opIdx]
				}
			}
		}

		sections[i] = ExpectedSection{
			Operand:      oc.Operand,
			Path:         oc.Path,
			Kind:         oc.Kind,
			Bytes:        sectionBytes,
			Files:        sectionFiles,
			OwnBytes:     sectionOwnBytes,
			AttributedTo: attributedTo,
			Rows:         rows,
		}
	}

	// SkippedUnreadable: every MarkUnreadable'd dir reachable from any
	// directory operand contributes 1 to the count (the production walker
	// emits one PermDenied per EACCES'd directory).
	var skippedUnreadable int64
	for u := range o.unreadable {
		for _, oc := range opCtxs {
			if oc.Kind == KindDir && isUnder(u, oc.Path) {
				skippedUnreadable++
				break
			}
		}
	}

	return &ExpectedScenario{
		Sections: sections,
		Totals: ExpectedTotals{
			Bytes:             totalBytes,
			Files:             totalFiles,
			Dirs:              totalDirs,
			SkippedUnreadable: skippedUnreadable,
		},
	}
}

// dirOwnBytes returns the OwnBytes for one DirNode: self-bytes (if this
// operand owns the dir-inode) + bytes from direct-child leaves this operand
// owns. Does NOT descend into subdirectories — that's rollupSubtree's job.
// Mirrors what reducer's Phase B writes into DirNode.OwnBytes.
func dirOwnBytes(o *Oracle, path string, opIdx int, dirOwners map[devIno]sighting, leafOwners map[devIno]sighting, mode Mode) int64 {
	d, ok := o.dirs[path]
	if !ok {
		return 0
	}
	di := devIno{d.Dev, d.Ino}
	var bytes int64
	// Self-bytes: under -l every sighting credits; else lex-min owner only.
	if mode.IsCountLinks() || (dirOwners[di].opIdx == opIdx && dirOwners[di].path == path) {
		bytes += dirSelfBytesOf(d, mode)
	}
	for lp, l := range o.leaves {
		if filepath.Dir(lp) != path {
			continue
		}
		ldi := devIno{l.Dev, l.Ino}
		// Leaf-bytes: same rule — under -l every sighting; else owner only.
		if mode.IsCountLinks() || (leafOwners[ldi].opIdx == opIdx && leafOwners[ldi].path == lp) {
			bytes += leafBytesOf(l, mode)
		}
	}
	return bytes
}

// dirOwnFiles returns the OwnFiles count for one DirNode: the number of
// direct-child leaves this operand owns (or every direct-child sighting
// under -l). Mirrors reducer's Phase B write to DirNode.OwnFiles.
// File count is mode-bit aware: CountLinks counts every sighting.
func dirOwnFiles(o *Oracle, path string, opIdx int, leafOwners map[devIno]sighting, mode Mode) int64 {
	var files int64
	for lp, l := range o.leaves {
		if filepath.Dir(lp) != path {
			continue
		}
		ldi := devIno{l.Dev, l.Ino}
		owner := leafOwners[ldi]
		if mode.IsCountLinks() || (owner.opIdx == opIdx && owner.path == lp) {
			files++
		}
	}
	return files
}

// rollupSubtree computes the rolled-up (Bytes, Files) for `path` and all
// its descendants, attributing contributions per mode: default = lex-min
// owner only; CountLinks = every sighting.
func rollupSubtree(o *Oracle, path string, opIdx int, dirOwners map[devIno]sighting, leafOwners map[devIno]sighting, mode Mode) (int64, int64) {
	var bytes, files int64
	if d, ok := o.dirs[path]; ok {
		di := devIno{d.Dev, d.Ino}
		owner := dirOwners[di]
		if mode.IsCountLinks() || (owner.opIdx == opIdx && owner.path == path) {
			bytes += dirSelfBytesOf(d, mode)
		}
		// Children: dirs under this path, leaves under this path.
		for dp := range o.dirs {
			if dp != path && filepath.Dir(dp) == path {
				cb, cf := rollupSubtree(o, dp, opIdx, dirOwners, leafOwners, mode)
				bytes += cb
				files += cf
			}
		}
		for lp := range o.leaves {
			if filepath.Dir(lp) == path {
				ll := o.leaves[lp]
				ldi := devIno{ll.Dev, ll.Ino}
				owner := leafOwners[ldi]
				if mode.IsCountLinks() || (owner.opIdx == opIdx && owner.path == lp) {
					bytes += leafBytesOf(ll, mode)
					files++
				}
			}
		}
	}
	return bytes, files
}

func sLess(pa string, ia int, pb string, ib int) bool {
	if pa != pb {
		return pa < pb
	}
	return ia < ib
}

func isUnder(path, root string) bool {
	if path == root {
		return true
	}
	// Avoid /foo matching /foobar.
	return strings.HasPrefix(path, root+string(filepath.Separator))
}

type devIno struct {
	Dev uint64
	Ino uint64
}

// sighting names which operand (opIdx) saw a path; used by Predict's
// argmin to pick the lex-min owner per (dev, ino).
type sighting struct {
	opIdx int
	path  string
}

func dirSelfBytesOf(d *dirEntry, mode Mode) int64 {
	if mode.Base() == ModeApparent {
		return 0
	}
	return d.Disk
}

func leafBytesOf(l *leafEntry, mode Mode) int64 {
	switch mode.Base() {
	case ModeApparent:
		switch l.Kind {
		case KindSpecial:
			return 0
		default:
			return l.Size
		}
	default:
		return l.Disk
	}
}

type leafInfo struct {
	Dev    uint64
	Ino    uint64
	Blocks int64
	Size   int64
}

type dirInfo struct {
	Dev    uint64
	Ino    uint64
	Blocks int64
}

func statLeaf(t *testing.T, path string) leafInfo {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat %s: %v", path, err)
	}
	s, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("non-syscall.Stat_t on %s", path)
	}
	return leafInfo{
		Dev:    uint64(s.Dev),
		Ino:    s.Ino,
		Blocks: int64(s.Blocks),
		Size:   fi.Size(),
	}
}

func statDir(t *testing.T, path string) dirInfo {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat dir %s: %v", path, err)
	}
	s, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("non-syscall.Stat_t on %s", path)
	}
	return dirInfo{
		Dev:    uint64(s.Dev),
		Ino:    s.Ino,
		Blocks: int64(s.Blocks),
	}
}

func mustMkdirAll(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
}

func isNotSupported(err error) bool {
	return err == syscall.EOPNOTSUPP || err == syscall.ENOSYS || err == syscall.EPERM
}

// ----------------------------------------------------------------------
// Standard fixtures (PHASE_1.md § 4.11).
// ----------------------------------------------------------------------

// NewSmallFlatTree: 5 files in one dir, no hardlinks, no symlinks.
func NewSmallFlatTree() *Spec {
	return &Spec{
		Name: "SmallFlatTree",
		Files: []FileSpec{
			{Path: "a", Bytes: []byte("aaaaa")},
			{Path: "b", Bytes: []byte("bb")},
			{Path: "c", Bytes: []byte("cccccccc")},
			{Path: "d", Bytes: nil},
			{Path: "e", Bytes: []byte("ee")},
		},
	}
}

// NewHardlinkAcrossDirs: SPEC § 6.5 Worked Example 1.
func NewHardlinkAcrossDirs() *Spec {
	return &Spec{
		Name: "HardlinkAcrossDirs",
		Dirs: []DirSpec{{Path: "a"}, {Path: "b"}, {Path: "c"}},
		Hard: []HardSpec{
			{Paths: []string{"a/f", "b/f"}, Bytes: []byte("hello world hardlink")},
		},
		Files: []FileSpec{
			{Path: "c/g", Bytes: []byte("regular file")},
		},
	}
}

// NewOverlappingFileOperand: Worked Example 2. Operands [`.`, `SPEC.md`].
func NewOverlappingFileOperand() *Spec {
	return &Spec{
		Name: "OverlappingFileOperand",
		Files: []FileSpec{
			{Path: "SPEC.md", Bytes: []byte("# fake spec\nhello world")},
			{Path: "other.txt", Bytes: []byte("other content")},
		},
	}
}

// NewOverlappingDirOperands: Worked Example 3. Operands [`/r`, `/r/sub`].
func NewOverlappingDirOperands() *Spec {
	return &Spec{
		Name: "OverlappingDirOperands",
		Dirs: []DirSpec{{Path: "sub"}},
		Files: []FileSpec{
			{Path: "sub/a", Bytes: []byte("a-contents")},
		},
	}
}

// NewEmptyTree: a single empty root dir.
func NewEmptyTree() *Spec {
	return &Spec{Name: "EmptyTree"}
}

// NewFileAsOperand: just one regular file, used as a non-dir root operand.
func NewFileAsOperand() *Spec {
	return &Spec{
		Name:  "FileAsOperand",
		Files: []FileSpec{{Path: "f.txt", Bytes: []byte("file contents")}},
	}
}

// NewSparseAndZeroByte materializes a zero-byte file alongside a regular
// file. Asserts that st_size and st_blocks*512 can diverge in apparent
// vs disk mode (PHASE_1.md § 4.11 sparse / zero-byte fixture).
func NewSparseAndZeroByte() *Spec {
	return &Spec{
		Name: "SparseAndZeroByte",
		Files: []FileSpec{
			{Path: "empty", Bytes: nil},
			{Path: "small", Bytes: []byte("small content")},
		},
	}
}

// NewHardlinkAcrossRoots: two CLI root operands share a hard-linked file
// inode. Phase 1's leafInodes dedup spans roots (SPEC § 3.3 "the global
// dedup maps carry between them"). Lex-min owner wins.
func NewHardlinkAcrossRoots() *Spec {
	return &Spec{
		Name: "HardlinkAcrossRoots",
		Dirs: []DirSpec{{Path: "alpha"}, {Path: "beta"}},
		Hard: []HardSpec{
			{Paths: []string{"alpha/shared", "beta/shared"}, Bytes: []byte("shared inode bytes")},
		},
		Files: []FileSpec{
			{Path: "alpha/own", Bytes: []byte("alpha-only")},
			{Path: "beta/own", Bytes: []byte("beta-only")},
		},
	}
}

// NewExact4096Dir: a directory with exactly 4096 regular files. Exercises
// the SPEC § 6.2 step 4 split-batch boundary — one Continued: true batch
// plus one Continued: false batch with zero entries. The reducer must
// still attribute all 4096 entries correctly.
func NewExact4096Dir() *Spec {
	files := make([]FileSpec, 4096)
	for i := range files {
		files[i] = FileSpec{
			Path:  filepath.Join("d", "f"+intToStr(i)),
			Bytes: []byte{0x00},
		}
	}
	return &Spec{Name: "Exact4096Dir", Files: files}
}

func intToStr(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// NewBigDirSplit: ~9000 entries in one dir (mix of regular files and a
// handful of empty subdirs, per PHASE_2.md § 4.11). Exercises ≥2
// mid-stream DirBatch splits (4096-cap streaming per SPEC § 6.2 step 4)
// AND verifies the reducer's subdir-vs-leaf handling across splits.
// Confirms ErrCounts reset between Continued: true batches and that the
// reducer attaches all chunks of the same (RootIdx, DirPath) to the same
// DirNode.
func NewBigDirSplit() *Spec {
	const totalFiles = 8990
	const totalDirs = 10
	files := make([]FileSpec, totalFiles)
	for i := range files {
		files[i] = FileSpec{
			Path:  filepath.Join("big", "f"+intToStr(i)),
			Bytes: []byte{0x00},
		}
	}
	dirs := make([]DirSpec, totalDirs)
	for i := range dirs {
		dirs[i] = DirSpec{Path: filepath.Join("big", "d"+intToStr(i))}
	}
	return &Spec{Name: "BigDirSplit", Files: files, Dirs: dirs}
}

// NewUnreadableSubdir: a directory tree where one subdir is chmod 0o000.
// Exercises SPEC § 6.2 step 1 EACCES path (ErrUnreadable: true, PermDenied=1,
// the dir's row still appears with its pre-stat'd self-bytes).
//
// AIDEV-NOTE: skipped under euid==0 (root bypasses mode bits). The PostBuild
// hook chmods AFTER the on-disk walk that seeds the oracle, so oracle.dirs
// captures the dir's self-bytes; the production walker then encounters the
// EACCES at run time. A t.Cleanup restores 0o755 so t.TempDir teardown
// succeeds.
func NewUnreadableSubdir() *Spec {
	return &Spec{
		Name: "UnreadableSubdir",
		Dirs: []DirSpec{{Path: "ok"}, {Path: "locked"}},
		Files: []FileSpec{
			{Path: "ok/a", Bytes: []byte("ok-content")},
			{Path: "locked/inside", Bytes: []byte("never-seen")},
		},
		PostBuild: func(t *testing.T, root string, oracle *Oracle) {
			locked := filepath.Join(root, "locked")
			if err := os.Chmod(locked, 0o000); err != nil {
				t.Fatalf("chmod 000 %s: %v", locked, err)
			}
			t.Cleanup(func() {
				_ = os.Chmod(locked, 0o755)
			})
			// Tell the oracle the locked subdir is inaccessible — its
			// children should be pruned from the prediction and
			// SkippedUnreadable should bump by 1.
			oracle.MarkUnreadable(locked)
		},
	}
}

// NewSymlinkAsOperand: single symlink to a 100-byte regular file. Two
// oracle predictions are relevant: (a) without -L, the operand is a
// symlink leaf accounting its own (link-inode) bytes (Phase 1 behavior);
// (b) with -L, the operand is the target's bytes (M7).
func NewSymlinkAsOperand() *Spec {
	return &Spec{
		Name:  "SymlinkAsOperand",
		Files: []FileSpec{{Path: "target", Bytes: make([]byte, 100)}},
		Links: []LinkSpec{{Path: "link", Target: "target"}},
	}
}

// NewSymlinkToDirTrailingSlash: /r/link -> d, plus /r/d/{f1,f2}. The
// fixture mirrors SPEC § 6.3 step 2: when the operand has a trailing
// slash AND Lstat reveals a symlink, a second Stat follows the link and
// walks the target as a directory. The test harness passes operand
// `<root>/link/` (with trailing slash).
func NewSymlinkToDirTrailingSlash() *Spec {
	return &Spec{
		Name: "SymlinkToDirTrailingSlash",
		Dirs: []DirSpec{{Path: "d"}},
		Files: []FileSpec{
			{Path: "d/f1", Bytes: []byte("file one bytes")},
			{Path: "d/f2", Bytes: []byte("file two bytes")},
		},
		Links: []LinkSpec{{Path: "link", Target: "d"}},
	}
}

// NewInTreeSymlinkNoFollow: /r/f (regular, 100 bytes per PHASE_2.md
// § 4.11) + /r/link -> f, walking /r. Without -L: both /r/f and
// /r/link appear; the symlink contributes its own (link-inode) bytes,
// not the target's. With -L (M7): the link resolves to f's inode,
// deduped via leafInodes.
func NewInTreeSymlinkNoFollow() *Spec {
	return &Spec{
		Name:  "InTreeSymlinkNoFollow",
		Files: []FileSpec{{Path: "f", Bytes: make([]byte, 100)}},
		Links: []LinkSpec{{Path: "link", Target: "f"}},
	}
}

// NewBrokenSymlinkInTree: /r/broken -> nonexistent. Without -L, fine —
// the symlink itself is accounted, target never stat'd (SPEC § 3.6
// "broken symlinks are fine"). With -L (M7): emits unconditional
// `cannot access ...: No such file or directory` to stderr + Other++.
func NewBrokenSymlinkInTree() *Spec {
	return &Spec{
		Name:  "BrokenSymlinkInTree",
		Files: []FileSpec{{Path: "real", Bytes: []byte("real content")}},
		Links: []LinkSpec{{Path: "broken", Target: "definitely-does-not-exist"}},
	}
}

// NewFifoSpecial: a single FIFO at /r/pipe. SPEC § 3.1: disk mode →
// st_blocks*512 (typically 0); apparent → 0. Skipped on platforms
// without mkfifo.
func NewFifoSpecial() *Spec {
	return &Spec{
		Name:     "FifoSpecial",
		Specials: []SpecialSpec{{Path: "pipe"}},
		Files:    []FileSpec{{Path: "regular", Bytes: []byte("regular contents")}},
	}
}

// PredictWithHisto runs Predict + a histogram prediction pass when
// opts.HistoSet has entries. Returns the same *ExpectedScenario as
// Predict(operands, opts.Mode), plus the new Histo field populated to
// mirror reducer.Result.Histo (PHASE_3.md § 4.9).
//
// AIDEV-NOTE: This is an independent reimplementation of the reducer's
// histogram updates (PHASE_3.md § 4.2.2 + § 4.2.3). Intentional duplication
// catches reducer bugs — same pattern as Phase 1/2 oracle.
func (o *Oracle) PredictWithHisto(operands []string, opts OracleOpts) *ExpectedScenario {
	scenario := o.Predict(operands, opts.Mode)
	if len(opts.HistoSet) == 0 {
		return scenario
	}

	// Build the Set with allocated accumulators per HistoSet.
	set := &PredictedHisto{}
	enabled := make(map[string]bool, len(opts.HistoSet))
	for _, id := range opts.HistoSet {
		enabled[id] = true
	}
	if enabled["size"] {
		set.Size = &histo.Size{}
	}
	if enabled["ext"] {
		set.Ext = &histo.Ext{}
	}
	if enabled["tree"] {
		set.Tree = &histo.Tree{}
	}

	// Re-derive the leaf/dir owner maps and the operand context set.
	opCtxs := make([]string, len(operands))
	opKinds := make([]string, len(operands))
	for i, op := range operands {
		abs, err := filepath.Abs(op)
		if err != nil {
			panic(fmt.Sprintf("oracle: Abs(%q): %v", op, err))
		}
		opCtxs[i] = filepath.Clean(abs)
		opKinds[i] = KindDir
		if _, isDir := o.dirs[opCtxs[i]]; !isDir {
			if l, ok := o.leaves[opCtxs[i]]; ok {
				opKinds[i] = l.Kind
			}
		}
	}
	// Operand-path set for shallow leaf gating.
	operandPaths := make(map[string]bool, len(opCtxs))
	for _, p := range opCtxs {
		operandPaths[p] = true
	}

	// Reach set: leaves & dirs accessible from any dir operand (and the
	// non-dir-operand leaves themselves).
	leafSightings := make(map[string][]sighting)
	dirSightings := make(map[string][]sighting)
	for i, p := range opCtxs {
		if opKinds[i] != KindDir {
			leafSightings[p] = append(leafSightings[p], sighting{opIdx: i, path: p})
			continue
		}
		for dp := range o.dirs {
			if isUnder(dp, p) {
				dirSightings[dp] = append(dirSightings[dp], sighting{opIdx: i, path: dp})
			}
		}
		for lp := range o.leaves {
			if isUnder(lp, p) {
				leafSightings[lp] = append(leafSightings[lp], sighting{opIdx: i, path: lp})
			}
		}
	}

	// dir-inode owner per (dev, ino).
	dirInodeOwners := make(map[devIno]sighting)
	for path, sights := range dirSightings {
		di := devIno{o.dirs[path].Dev, o.dirs[path].Ino}
		for _, s := range sights {
			cur, ok := dirInodeOwners[di]
			if !ok || sLess(s.path, s.opIdx, cur.path, cur.opIdx) {
				dirInodeOwners[di] = s
			}
		}
	}

	// leaf-inode owner per (dev, ino).
	leafInodeOwners := make(map[devIno]sighting)
	for path, sights := range leafSightings {
		l := o.leaves[path]
		di := devIno{l.Dev, l.Ino}
		for _, s := range sights {
			cur, ok := leafInodeOwners[di]
			if !ok || sLess(s.path, s.opIdx, cur.path, cur.opIdx) {
				leafInodeOwners[di] = s
			}
		}
	}

	// Leaf histogram pass (size + ext).
	if set.Size != nil || set.Ext != nil {
		for path, sights := range leafSightings {
			l := o.leaves[path]
			di := devIno{l.Dev, l.Ino}
			owner := leafInodeOwners[di]
			bytes := leafBytesOf(l, opts.Mode)
			for _, s := range sights {
				isOwner := opts.Mode.IsCountLinks() ||
					(s.opIdx == owner.opIdx && s.path == owner.path)
				if !isOwner {
					continue
				}
				// Shallow gate: only operand-root direct children contribute.
				if opts.Mode.IsShallow() {
					parent := filepath.Dir(s.path)
					if !operandPaths[parent] && s.path != parent {
						// For non-dir operands, the "parent" check doesn't
						// apply — the leaf IS the operand root. Allow when
						// the leaf path is itself an operand.
						if !operandPaths[s.path] {
							continue
						}
					}
				}
				if set.Size != nil {
					set.Size.AddFile(bytes)
				}
				if set.Ext != nil && l.Kind == KindFile {
					set.Ext.AddFile(filepath.Base(path), bytes)
				}
			}
		}
	}

	// Tree histogram pass (dir-level). Not shallow-gated.
	if set.Tree != nil {
		for path, sights := range dirSightings {
			d := o.dirs[path]
			di := devIno{d.Dev, d.Ino}
			owner := dirInodeOwners[di]
			// Compute fanout: direct-child dirs + direct-child leaves.
			fanout := 0
			for dp := range o.dirs {
				if dp != path && filepath.Dir(dp) == path {
					fanout++
				}
			}
			for lp := range o.leaves {
				if filepath.Dir(lp) == path {
					fanout++
				}
			}
			// Depth = lex distance from owner's operand root path.
			depthOf := func(operandPath, dirPath string) int {
				if dirPath == operandPath {
					return 0
				}
				rel := strings.TrimPrefix(dirPath, operandPath+string(filepath.Separator))
				return strings.Count(rel, string(filepath.Separator)) + 1
			}
			for _, s := range sights {
				isOwner := opts.Mode.IsCountLinks() ||
					(s.opIdx == owner.opIdx && s.path == owner.path)
				if !isOwner {
					continue
				}
				depth := depthOf(opCtxs[s.opIdx], path)
				set.Tree.AddDir(depth, fanout)
			}
		}
	}

	scenario.Histo = set
	return scenario
}
