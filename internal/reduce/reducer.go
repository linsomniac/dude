// Package reduce implements the two-phase reducer that drains a DirBatch /
// RootEntry sink stream and produces the per-root output tree consumed by
// the renderer. See SPEC.md § 6.5 and PHASE_1.md § 4.5.
package reduce

import (
	"context"
	"path/filepath"

	"github.com/jafo/dude/internal/histo"
	"github.com/jafo/dude/internal/model"
)

// ReducerOptions tunes the reducer's behavior. Phase 1 wires only
// All fields shipped through Phase 2; Progress hook added in M9.
type ReducerOptions struct {
	// ApparentSize mirrors WalkOptions.ApparentSize. The reducer needs it
	// for resolving RootEntry leaf Bytes from RootSpec (specials → 0 in
	// apparent, regular files → Size, etc.). DirBatches already carry
	// pre-resolved Entry.Bytes from the walker.
	ApparentSize bool
	// CountLinks (-l) skips lex-attribution; every sighting counts.
	CountLinks bool
	// RenderDepth bounds how deep DirNode.Leaves is retained after Phase B
	// (1 = flat output; deeper for Phase 3 --tree).
	RenderDepth int
	// Shallow skips Phase C rollup; node.Bytes is set to OwnBytes via a
	// final copyOwnToTotal pass so the renderer stays branch-free.
	Shallow bool
	// Progress is an opt-in per-entry progress driver. Phase A calls
	// AddEntry / AddErrs / AddDir as batches stream in. Nil disables
	// (PHASE_2.md § 4.4.2 / § 4.5).
	Progress ProgressHook
	// Histo is the set of opt-in histogram accumulators. Nil = no
	// histograms (cost-free; PHASE_3.md § 4.2.1). Phase B's per-leaf hook
	// updates size/ext under the inclusion predicate; phaseBHistoTree
	// updates tree once per owner dir.
	Histo *histo.Set
}

// ProgressHook is the subset of *progress.Progress the reducer uses.
// Defined here as an interface so internal/reduce has no dependency on
// internal/progress (which is a leaf package).
type ProgressHook interface {
	AddEntry(bytes int64)
	AddErrs(errs model.ErrCounts)
	AddDir(path string)
}

// RootDescriptor pairs a user-supplied operand string with its post-stat
// RootSpec. The reducer seeds Result.Roots from the descriptor list at the
// top of Run so even operands that never emit any sink event (cancelled
// before walk starts) still appear in the output with a well-formed
// RootInfo (PHASE_1.md § 4.5).
type RootDescriptor struct {
	Operand string
	Spec    model.RootSpec
}

// Result is the reducer's output: per-root info + aggregated totals + a
// flag noting whether the run was cancelled mid-walk. The CLI maps
// Interrupted to exit code 2; the renderer marks output accordingly.
type Result struct {
	Roots       []*RootInfo
	Totals      Totals
	Interrupted bool
	// Histo points to the histogram set the reducer was configured with
	// (same pointer as ReducerOptions.Histo). Nil unless --histo was
	// enabled. The renderer reads this for the optional histograms field
	// in JSON and the histogram blocks in text output (PHASE_3.md § 4.2.1).
	Histo *histo.Set
}

// RootInfo carries per-operand state the renderer needs. AttributedTo
// describes only the ROOT INODE — descendants under this operand may still
// own *their* bytes via leaf attribution (PHASE_1.md § 4.5).
type RootInfo struct {
	Operand      string
	Spec         model.RootSpec
	Node         *model.DirNode
	AttributedTo int // -1 if this root's root inode is the lex-min owner; else winner.RootIdx
}

// Totals aggregates run-wide counts. PermDenied/NotFound/OtherErrors come
// from rolling up every DirBatch.Errs (single source of truth, SPEC § 6.9).
type Totals struct {
	Bytes       int64
	Files       int64
	Dirs        int64
	PermDenied  int64
	NotFound    int64
	OtherErrors int64
}

// dirKey identifies one DirNode in dirNodes: overlapping roots produce
// distinct trees so we don't collapse them on path alone.
type dirKey struct {
	RootIdx int
	Path    string
}

// Reducer holds the cross-phase accounting state. Single-goroutine —
// only Run touches the maps. The constructor deliberately omits the
// *console.Writer argument from PHASE_1.md § 4.5: the reducer only
// aggregates counts; user-facing messages are walker-side (perm
// sentinel via the perm callback; -L diagnostics via the broken/cycle
// channels). Progress is consumed through the ProgressHook interface
// (`ReducerOptions.Progress`).
type Reducer struct {
	opts ReducerOptions

	dirNodes    map[dirKey]*model.DirNode
	initialized map[dirKey]bool
	dirInodes   map[model.DevIno]*model.DirInodeRec
	leafInodes  map[model.DevIno]*model.LeafInodeRec

	rootInfo []*RootInfo
	totals   Totals
}

// New constructs a Reducer with the given options. The returned Reducer is
// single-use — Run is meant to be called once per process invocation.
func New(opts ReducerOptions) *Reducer {
	if opts.RenderDepth <= 0 {
		opts.RenderDepth = 1
	}
	return &Reducer{opts: opts}
}

// Run drains the sink, applies Phase B (attribution + post-pass) and Phase
// C (rollup), and returns the assembled Result. The ctx is consulted only
// for the Interrupted flag — Phase B/C always run, so partial output is
// internally consistent (SPEC § 6.5 / PHASE_1.md § 4.5 cancellation
// behavior).
func (r *Reducer) Run(ctx context.Context, sink <-chan model.ReducerInput, roots []RootDescriptor) (*Result, error) {
	// Seed root placeholders so every operand has a RootInfo even if no
	// events arrive for it (cancellation, unstarted root).
	r.dirNodes = make(map[dirKey]*model.DirNode)
	r.initialized = make(map[dirKey]bool)
	r.dirInodes = make(map[model.DevIno]*model.DirInodeRec)
	r.leafInodes = make(map[model.DevIno]*model.LeafInodeRec)
	r.rootInfo = make([]*RootInfo, len(roots))
	for i, rd := range roots {
		node := &model.DirNode{
			Path:    rd.Spec.Path,
			RootIdx: i,
			Dev:     rd.Spec.Dev,
			Depth:   0, // operand root
		}
		r.rootInfo[i] = &RootInfo{
			Operand:      rd.Operand,
			Spec:         rd.Spec,
			Node:         node,
			AttributedTo: -1,
		}
	}

	// Phase A — drain the sink.
	r.phaseA(sink)
	interrupted := ctx.Err() != nil

	// Phase B.1 — directory self-bytes attribution.
	r.phaseB1()
	// Phase B.2 — leaf attribution.
	r.phaseB2()
	// Phase B post-pass — compute AttributedTo, run the tree-histogram
	// pass (needs dirInodes alive AND Leaves un-pruned for fanout), then
	// drop the inode maps and prune Leaves.
	r.computeAttributedTo()
	r.phaseBHistoTree()
	r.dirInodes = nil
	r.leafInodes = nil
	r.pruneLeaves()

	// Phase C — rollup unless Shallow.
	if !r.opts.Shallow {
		for _, ri := range r.rootInfo {
			rollup(ri.Node)
		}
	} else {
		// Shallow path: skip rollup, but copy OwnBytes → Bytes per node so
		// the flat/JSON renderers stay branch-free (they always read
		// Node.Bytes / Node.Files). PHASE_2.md § 4.4.1.
		for _, ri := range r.rootInfo {
			copyOwnToTotal(ri.Node)
		}
	}

	// Aggregate run-wide Bytes / Files from each root's contribution.
	// Non-shallow: ri.Node.Bytes / Files are the rolled-up totals.
	// Shallow: ri.Node.Bytes / Files were just set to OwnBytes/OwnFiles by
	// copyOwnToTotal, so the totals are Σ root.OwnBytes / Σ root.OwnFiles
	// (PHASE_2.md § 4.4.1 — "Totals.Bytes = Σ root.OwnBytes").
	for _, ri := range r.rootInfo {
		r.totals.Bytes += ri.Node.Bytes
		r.totals.Files += ri.Node.Files
	}

	return &Result{
		Roots:       r.rootInfo,
		Totals:      r.totals,
		Interrupted: interrupted,
		Histo:       r.opts.Histo,
	}, nil
}

// phaseA drains the sink, classifying each input as DirBatch (real
// directory enumeration) or RootEntry (non-dir root operand).
func (r *Reducer) phaseA(sink <-chan model.ReducerInput) {
	for ri := range sink {
		switch v := ri.(type) {
		case model.DirBatch:
			r.handleDirBatch(v)
		case model.RootEntry:
			r.handleRootEntry(v)
		default:
			// Unexpected — defensive; the sealed-interface design
			// (SPEC § 6.3) prevents this in practice.
		}
	}
}

// handleDirBatch applies Phase A step 1-5 for a single DirBatch.
//
// AIDEV-NOTE: parent lookup relies on emit-before-push (SPEC § 6.2): a
// child's DirBatch arrives only after the parent's first batch, so
// dirNodes[parent key] is guaranteed present when Depth > 0.
func (r *Reducer) handleDirBatch(b model.DirBatch) {
	key := dirKey{RootIdx: b.RootIdx, Path: b.DirPath}
	node, exists := r.dirNodes[key]
	if !exists {
		if b.Depth == 0 {
			// First batch for a root operand: reuse the pre-seeded
			// placeholder so RootInfo.Node remains the same pointer
			// across the run.
			node = r.rootInfo[b.RootIdx].Node
		} else {
			node = &model.DirNode{
				Path:    b.DirPath,
				RootIdx: b.RootIdx,
				Depth:   b.Depth,
			}
		}
		r.dirNodes[key] = node
	}
	if !r.initialized[key] {
		// One-time init for this DirNode: SelfBytes, parent wiring,
		// dir-inode sighting registration.
		node.SelfBytes = b.DirBytes
		node.Dev = b.DirDev
		if b.Depth > 0 {
			parent := r.dirNodes[dirKey{RootIdx: b.RootIdx, Path: filepath.Dir(b.DirPath)}]
			// Parent MUST exist per emit-before-push. If somehow it
			// doesn't (e.g. a malformed sink stream), we silently
			// orphan the node — Phase C rollup just won't reach it.
			if parent != nil {
				parent.Children = append(parent.Children, node)
				node.Parent = parent
			}
		}
		// Register dir-inode sighting.
		di := model.DevIno{Dev: b.DirDev, Ino: b.DirIno}
		rec := r.dirInodes[di]
		if rec == nil {
			rec = &model.DirInodeRec{SelfBytes: b.DirBytes}
			r.dirInodes[di] = rec
		}
		rec.Sightings = append(rec.Sightings, model.DirSighting{Node: node, RootIdx: b.RootIdx})
		r.initialized[key] = true
	}

	// Step 2: process leaf entries (always — Continued batches carry
	// additional entries for the same DirNode).
	for i := range b.Entries {
		e := b.Entries[i]
		leaf := &model.LeafResult{
			Name:     e.Name,
			FullPath: filepath.Join(b.DirPath, e.Name),
			Kind:     e.Kind,
			Dev:      e.Dev,
			Ino:      e.Ino,
			Parent:   node,
		}
		node.Leaves = append(node.Leaves, leaf)

		li := model.DevIno{Dev: e.Dev, Ino: e.Ino}
		rec := r.leafInodes[li]
		if rec == nil {
			rec = &model.LeafInodeRec{Bytes: e.Bytes}
			r.leafInodes[li] = rec
		}
		rec.Sightings = append(rec.Sightings, model.LeafSighting{Leaf: leaf, RootIdx: b.RootIdx})

		// Phase 2 progress hook: per-entry counters update as entries
		// stream in (incremental visibility for big-dir batches).
		if r.opts.Progress != nil {
			r.opts.Progress.AddEntry(e.Bytes)
		}
	}

	// Step 5: aggregate ErrCounts. ErrCounts.PermDenied is the
	// authoritative source for the footer / JSON skipped_unreadable.
	r.totals.PermDenied += int64(b.Errs.PermDenied)
	r.totals.NotFound += int64(b.Errs.NotFound)
	r.totals.OtherErrors += int64(b.Errs.Other)

	// Phase 2 progress hook: per-batch error trio (surfaces as the
	// scanning line accrues "47 unreadable · 3 disappeared · ..." live).
	if r.opts.Progress != nil && (b.Errs.PermDenied|b.Errs.NotFound|b.Errs.Other) != 0 {
		r.opts.Progress.AddErrs(b.Errs)
	}

	// Dir count: 1 per dir, only on the final (Continued: false) batch
	// — so a 4096-split big dir still counts as one dir.
	if !b.Continued {
		r.totals.Dirs++
		if r.opts.Progress != nil {
			r.opts.Progress.AddDir(b.DirPath)
		}
	}
}

// handleRootEntry applies the Phase A RootEntry path for a non-directory
// root operand.
func (r *Reducer) handleRootEntry(re model.RootEntry) {
	synth := r.rootInfo[re.Spec.Idx].Node // pre-seeded placeholder
	leaf := &model.LeafResult{
		Name:     filepath.Base(re.Spec.Path),
		FullPath: re.Spec.Path,
		Kind:     re.Spec.Kind,
		Dev:      re.Spec.Dev,
		Ino:      re.Spec.Ino,
		Parent:   synth,
	}
	synth.Leaves = append(synth.Leaves, leaf)
	bytes := rootEntryBytes(re.Spec, r.opts.ApparentSize)
	di := model.DevIno{Dev: re.Spec.Dev, Ino: re.Spec.Ino}
	rec := r.leafInodes[di]
	if rec == nil {
		rec = &model.LeafInodeRec{Bytes: bytes}
		r.leafInodes[di] = rec
	}
	rec.Sightings = append(rec.Sightings, model.LeafSighting{Leaf: leaf, RootIdx: re.Spec.Idx})

	// Phase 2 progress hook: non-dir root operands count too.
	// Without this, `dude --progress=always /path/to/file` would
	// render `0 files · 0 B`.
	if r.opts.Progress != nil {
		r.opts.Progress.AddEntry(bytes)
	}
}

// rootEntryBytes resolves the accounted bytes for a non-directory root in
// the configured mode (SPEC § 3.1 / PHASE_1.md § 4.5 RootEntry note).
func rootEntryBytes(spec model.RootSpec, apparent bool) int64 {
	if apparent {
		switch spec.Kind {
		case model.KindFile, model.KindSymlink:
			return spec.Size
		case model.KindSpecial, model.KindDir:
			return 0
		}
		return 0
	}
	return spec.Blocks
}

// phaseB1 attributes directory self-bytes. Default branch: lex-(Path,
// RootIdx) argmin wins. CountLinks (-l) credits every sighting fully
// (Phase 2; the hook is here so the reducer's shape doesn't change later).
//
// AIDEV-NOTE: Phase B runs over whatever Phase A collected — partial
// state from cancellation is still internally consistent (deduped, rolled
// up). The renderer signals partial-ness via Result.Interrupted.
func (r *Reducer) phaseB1() {
	for _, rec := range r.dirInodes {
		if len(rec.Sightings) == 0 {
			continue
		}
		if r.opts.CountLinks {
			for _, s := range rec.Sightings {
				s.Node.OwnBytes += rec.SelfBytes
			}
			continue
		}
		owner := argminDirSighting(rec.Sightings)
		owner.Node.OwnBytes += rec.SelfBytes
	}
}

// phaseB2 attributes leaf bytes. Owner sets Leaf.Bytes/Files + bumps
// parent.OwnBytes/OwnFiles; losers stay at 0 (or full account under -l).
func (r *Reducer) phaseB2() {
	for _, rec := range r.leafInodes {
		if len(rec.Sightings) == 0 {
			continue
		}
		if r.opts.CountLinks {
			for _, s := range rec.Sightings {
				s.Leaf.Bytes = rec.Bytes
				s.Leaf.Files = 1
				s.Leaf.Parent.OwnBytes += rec.Bytes
				s.Leaf.Parent.OwnFiles += 1
				r.histoAddLeaf(s.Leaf)
			}
			continue
		}
		owner := argminLeafSighting(rec.Sightings)
		owner.Leaf.Bytes = rec.Bytes
		owner.Leaf.Files = 1
		owner.Leaf.Parent.OwnBytes += rec.Bytes
		owner.Leaf.Parent.OwnFiles += 1
		r.histoAddLeaf(owner.Leaf)
		// Losing sightings: Bytes/Files stay zero by zero-value default.
	}
}

// histoAddLeaf updates the size & ext histograms for a leaf that has just
// been attributed (Files > 0 by construction at this callsite). Under
// --shallow the predicate tightens to operand-root direct children only,
// matching shallow Totals.Files aggregation (PHASE_3.md § 4.2.2).
func (r *Reducer) histoAddLeaf(leaf *model.LeafResult) {
	if r.opts.Histo == nil {
		return
	}
	if r.opts.Shallow && (leaf.Parent == nil || leaf.Parent.Depth != 0) {
		return
	}
	r.opts.Histo.Size.AddFile(leaf.Bytes)
	if leaf.Kind == model.KindFile {
		r.opts.Histo.Ext.AddFile(leaf.Name, leaf.Bytes)
	}
}

// phaseBHistoTree updates the tree histogram. Runs BETWEEN
// computeAttributedTo and the dirInodes/leafInodes drop + pruneLeaves so
// owner-determination and fanout (counted as len(Children) + len(Leaves)
// before pruning) both reflect post-Phase-B state with full data
// (PHASE_3.md § 4.2.3).
//
// Tree histogram is NOT shallow-gated: it describes the walked directory
// shape, which is independent of leaf-attribution policy.
func (r *Reducer) phaseBHistoTree() {
	if r.opts.Histo == nil || r.opts.Histo.Tree == nil {
		return
	}
	for _, rec := range r.dirInodes {
		if len(rec.Sightings) == 0 {
			continue
		}
		if r.opts.CountLinks {
			for _, s := range rec.Sightings {
				fanout := len(s.Node.Children) + len(s.Node.Leaves)
				r.opts.Histo.Tree.AddDir(s.Node.Depth, fanout)
			}
			continue
		}
		owner := argminDirSighting(rec.Sightings)
		fanout := len(owner.Node.Children) + len(owner.Node.Leaves)
		r.opts.Histo.Tree.AddDir(owner.Node.Depth, fanout)
	}
}

// computeAttributedTo fills RootInfo.AttributedTo for every root by
// consulting the (still-populated) inode maps. MUST run before the maps
// are dropped.
//
// Under -l (CountLinks) owner selection is skipped (every sighting is
// fully credited per SPEC § 3.2 / § 6.5), so no root is ever "attributed
// to" another — AttributedTo stays -1 for all.
//
// AIDEV-NOTE: this verifies the *current* root actually has a sighting
// in the rec before computing attribution. Otherwise an overlapping
// operand that never started (cancellation arrived before its walk)
// could be wrongly labeled as attributed to the operand that DID walk
// its inode — see PHASE_1.md § 4.5 "unstarted root" clause.
func (r *Reducer) computeAttributedTo() {
	if r.opts.CountLinks {
		return
	}
	for i, ri := range r.rootInfo {
		di := model.DevIno{Dev: ri.Spec.Dev, Ino: ri.Spec.Ino}
		switch ri.Spec.Kind {
		case model.KindDir:
			rec, ok := r.dirInodes[di]
			if !ok || len(rec.Sightings) == 0 {
				continue // unstarted root
			}
			// Confirm root i has its own sighting in the rec. A
			// successful overlapping walk by an earlier root may have
			// populated the rec without this root ever starting.
			if !hasDirSighting(rec.Sightings, i) {
				continue
			}
			owner := argminDirSighting(rec.Sightings)
			if owner.RootIdx != i {
				r.rootInfo[i].AttributedTo = owner.RootIdx
			}
		case model.KindFile, model.KindSymlink, model.KindSpecial:
			rec, ok := r.leafInodes[di]
			if !ok || len(rec.Sightings) == 0 {
				continue
			}
			if !hasLeafSighting(rec.Sightings, i) {
				continue
			}
			owner := argminLeafSighting(rec.Sightings)
			if owner.RootIdx != i {
				r.rootInfo[i].AttributedTo = owner.RootIdx
			}
		}
	}
}

func hasDirSighting(s []model.DirSighting, rootIdx int) bool {
	for _, x := range s {
		if x.RootIdx == rootIdx {
			return true
		}
	}
	return false
}

func hasLeafSighting(s []model.LeafSighting, rootIdx int) bool {
	for _, x := range s {
		if x.RootIdx == rootIdx {
			return true
		}
	}
	return false
}

// pruneLeaves drops out-of-window leaves from every DirNode. For Phase 1
// (flat output), only the root level retains leaves — descendant
// directories' leaves are unused by the flat renderer and can be released.
// (SPEC § 6.5 Leaf retention.)
func (r *Reducer) pruneLeaves() {
	for _, ri := range r.rootInfo {
		pruneLeavesRecur(ri.Node, 0, r.opts.RenderDepth)
	}
}

func pruneLeavesRecur(n *model.DirNode, depth, maxDepth int) {
	if n == nil {
		return
	}
	if depth >= maxDepth {
		n.Leaves = nil
	}
	for _, c := range n.Children {
		pruneLeavesRecur(c, depth+1, maxDepth)
	}
}

// rollup applies Phase C: post-order traversal summing children into
// node.Bytes and node.Files.
func rollup(n *model.DirNode) {
	if n == nil {
		return
	}
	for _, c := range n.Children {
		rollup(c)
	}
	n.Bytes = n.OwnBytes
	n.Files = n.OwnFiles
	for _, c := range n.Children {
		n.Bytes += c.Bytes
		n.Files += c.Files
	}
}

// copyOwnToTotal sets Node.Bytes/Files = Node.OwnBytes/OwnFiles for every
// node in the subtree. Used under --shallow so the flat/JSON renderers
// can keep reading Node.Bytes/Files unconditionally without branching on
// the mode (PHASE_2.md § 4.4.1).
func copyOwnToTotal(n *model.DirNode) {
	if n == nil {
		return
	}
	n.Bytes = n.OwnBytes
	n.Files = n.OwnFiles
	for _, c := range n.Children {
		copyOwnToTotal(c)
	}
}

// argminDirSighting returns the lex-(Path, RootIdx) minimum sighting.
func argminDirSighting(s []model.DirSighting) model.DirSighting {
	best := s[0]
	for i := 1; i < len(s); i++ {
		x := s[i]
		if x.Node.Path < best.Node.Path ||
			(x.Node.Path == best.Node.Path && x.RootIdx < best.RootIdx) {
			best = x
		}
	}
	return best
}

// argminLeafSighting returns the lex-(FullPath, RootIdx) minimum sighting.
func argminLeafSighting(s []model.LeafSighting) model.LeafSighting {
	best := s[0]
	for i := 1; i < len(s); i++ {
		x := s[i]
		if x.Leaf.FullPath < best.Leaf.FullPath ||
			(x.Leaf.FullPath == best.Leaf.FullPath && x.RootIdx < best.RootIdx) {
			best = x
		}
	}
	return best
}

// FilesInRun returns the total file count after Phase B/C. Test helper.
func (r *Reducer) FilesInRun() int64 {
	var n int64
	for _, ri := range r.rootInfo {
		n += ri.Node.Files
	}
	return n
}
