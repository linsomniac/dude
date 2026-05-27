# Phase 3 — Tree view & histograms

> **Purpose:** Phase 1 shipped a correct flat renderer. Phase 2 filled in the `du`-parity ergonomics (`-L`, `-l`, `-x`, `--exclude`, `--shallow`, sort/color/progress, `--si`). Phase 3 is the **analytics layer**: an indented tree renderer with `--depth N`, inline Unicode size bars (`--bars`), and the three optional histograms (`--histo=size|ext|tree|all`). Histograms are wired *inside* the reducer (SPEC § 6.6) so enabling one costs an extra counter update per accounted entry — disabling all of them is free.
> **Reference:** [SPEC.md § 13](./SPEC.md) Phase 3 row. Implementation contracts: § 6.6 (histogram package shape: `size = (count, bytes) per bucket`, `ext = lowercased-extension map capped at 8 chars`, `tree = depth+fanout counts`), § 6.8 (renderer adds `tree.go`, `histo.go`), § 8 (no new wire types — histograms live in the reducer only), § 9.2 (tree output — operand row is a sized line; children indent under it), § 9.3 (histogram blocks; SPEC's worked example explicitly defines `fanout ≥100` as the "trouble spot" bucket — Phase 3 contracts the 4-bucket split `0`, `1-9`, `10-99`, `≥100` around it), § 9.4 (JSON `histograms` field, present only on request — Phase 3 keeps schema v1).
> **Definition of Done:** see § 6 below.

---

## 1. Scope

In scope (Phase 3 must ship all of these):

- **`--tree`** — Indented hierarchical output, depth-bounded by `--depth N` (default 3, 0 disables descent — `--tree --depth=0` renders one sized operand-root row per operand, matching SPEC § 9.2's row layout). Reuses the reducer's `DirNode` tree built in Phase 1; the **leaf-retention pass** (SPEC § 6.5 "Leaf retention") sets `RenderDepth = max(1, opts.Depth)` (see the "Leaf retention" bullet below for the off-by-one derivation). Tree rendering is a pure-output feature: it requires one model addition (`DirNode.Depth`; see § 4.2.3) but no new reducer accounting state.
- **`--depth N`** — Bound for `--tree`. Validation: `N` must be `≥ 0`; negative → CLI parse error → exit 1. `--depth` without `--tree` is a CLI error (the flag has no effect in flat mode and silently accepting it would mask user typos); detected via `cobra.Command.Flags().Changed("depth")` so the cobra default (3) doesn't trip the rejection. **`--bars` does NOT require `--tree`** — bars work in both flat and tree output (the bar column is local to each section's rendered rows, scaled to that section's max-row bytes).
- **`--bars`** — Inline Unicode size bars (full block `█`, light shade `░`, 6-cell wide column). Scaled **per-section** to the largest row in that section (so a small section doesn't get a flatlined bar just because a bigger section exists). Zero-byte rows render as 6 light cells (`░░░░░░`) so the column doesn't visually disappear. Works in both flat and tree output. JSON output is **never** affected by `--bars`.
- **`--histo=size|ext|tree|all`** — Repeatable (`--histo=size --histo=ext` equivalent to `--histo=size,ext`); `all` is a shorthand for the three. Each enabled histogram lives as a counter inside the reducer; updated in **Phase B** (post-attribution) for `size` and `ext`, and in the **post-Phase-B pre-Phase-C dir-traversal pass** (before `dirInodes` is dropped and before leaves are pruned) for `tree`.
  - **`size` and `ext` (leaf-level histograms)** are gated on `Leaf.Files > 0` (owners under default dedup, every sighting under `-l`), so dedup-loser sightings (which already render with 0 files/0 bytes in the flat/tree output) contribute nothing. **Under `--shallow` the gate tightens to `s.Leaf.Parent.Depth == 0`** — only direct-child leaves of operand roots contribute, matching `Totals.Files`'s shallow-scope (reducer's shallow totals branch sums operand-root `OwnFiles` only). This preserves `Σ size.bucket.count == result.totals.files` (count-conservation) under all four combinations of `-l` × `--shallow`; see DoD § 6.
  - **`tree` (dir-level histogram)** is gated at the dir-owner level: one AddDir per Phase-B.1 lex-min directory owner (or per sighting under `-l`). `--shallow` does NOT change the tree-histogram inclusion rule — the histogram describes the shape of the directory tree the reducer walked, which is independent of how leaf bytes get attributed. (A user analyzing tree structure wants to see all walked directories; `--shallow` is a leaf-rendering policy, not a tree-shape policy.)
  - **`size`** — Fixed buckets, from SPEC § 6.6 / § 9.3. Right-exclusive boundaries (Phase 3 design choice to make classification unambiguous): `<1 KiB` = `[0, 1<<10)`, `1-10 KiB` = `[1<<10, 10<<10)`, `10-100 KiB` = `[10<<10, 100<<10)`, `100 KiB-1 MiB` = `[100<<10, 1<<20)`, `1-10 MiB` = `[1<<20, 10<<20)`, `10-100 MiB` = `[10<<20, 100<<20)`, `100 MiB-1 GiB` = `[100<<20, 1<<30)`, `1-10 GiB` = `[1<<30, 10<<30)`, `≥10 GiB` = `[10<<30, ∞)`.
  - **`ext`** — `map[string]*ExtStat` keyed by lowercased file extension. Extension extraction (Phase 3 design choice, since SPEC § 6.6 just says "lowercased, capped 8 chars" without specifying which 8): `strings.ToLower(filepath.Ext(name))`, strip the leading dot, then truncate to the **last 8 ASCII chars** (suffix is more discriminating than prefix for things like `.something_long_name`). Empty key (`""`) catches files without extension. Histogram-inclusion is restricted to **regular files only** (`EntryKind == KindFile`) — a Phase 3 design choice consistent with SPEC § 6.6's "Top extensions" terminology; symlinks, directories, and specials have no semantically-meaningful extension. (Multi-segment extensions like `.tar.gz` resolve to `"gz"` because `filepath.Ext` returns only the final segment — stdlib behavior, documented.)
  - **`tree`** — Two arrays of `int64`: `depthCounts[64]` (depth clamped to 63) and `fanoutBuckets[4]` (Phase 3 design choice consistent with SPEC § 9.3's worked example: `0`, `1-9`, `10-99`, `≥100`. SPEC's example shows only the `≥100` "trouble spot" bucket explicitly; the 0/1-9/10-99 split is Phase 3's elaboration). Counts the number of directory nodes at each depth and with each fanout (`= len(node.Children) + len(node.Leaves)`, captured BEFORE leaf pruning). One AddDir call per directory **owner** (Phase B.1's lex-min winner) — non-owner aliases under `-L` or overlapping operands contribute nothing. Under `-l`, every dir-inode sighting is an owner, so every sighting contributes.
- **Histogram renderer** (`internal/render/histo.go`) — Renders each enabled histogram as a block below the main flat/tree output. Order: `size → ext → tree` (matches `--histo=all`'s natural reading order). Each block emits a header + rows; the **renderer's bars** for the histogram are inline (always present in histogram blocks regardless of the `--bars` flag).
- **JSON `histograms` field** (SPEC § 9.4) — When any `--histo` is enabled, JSON output gains a top-level `histograms` object whose keys are exactly the enabled set (`"size"`, `"ext"`, `"tree"`). Schema versioning stays at **v1** — SPEC § 9.4 already allows a top-level `histograms` field "present only if requested," so adding it doesn't break the schema contract; absent histograms = absent field. JSON `--si` / `--bytes` invariance still holds (PHASE_2.md § 4.7 contract): histogram values are raw counts and raw bytes, never units-formatted in JSON.
- **`--tree --shallow`** — Allowed (no rejection). Under `--shallow`, the reducer's existing `copyOwnToTotal` pass (PHASE_2.md § 4.4.1) populates `Node.Bytes`/`Files` from `OwnBytes`/`OwnFiles`. The tree renderer reads `Node.Bytes`/`Files` unchanged — each row shows its **directory self-bytes plus its directly-owned leaf bytes** (i.e. `OwnBytes` = dir self-bytes from Phase B.1 + sum of owner-leaf bytes from Phase B.2 for direct children), with no rollup into the row's value. Indentation rules are identical to non-shallow tree mode. Documented in DoD as a smoke test rather than a `du`-parity claim (`du` has no `--shallow` equivalent, same as Phase 2).
- **`--bars` for flat output (M2)** plus **`--tree` rendering (M3)**: split into two milestones so M2 leaves a fully-working flat-with-bars binary before M3 introduces the more complex tree renderer.
- **Leaf retention** — The Phase 1 reducer drops `DirNode.Leaves` past `opts.RenderDepth` (= 1 in Phase 1, flat mode only). `pruneLeavesRecur` (reducer.go:479) drops leaves when `depth >= RenderDepth`; a leaf attached to a dir at depth K renders at depth K+1, so for visible depths up to N we want to keep leaves on dirs at depth ≤ N-1, i.e. `RenderDepth = N`. Phase 3 wires `RenderDepth = max(1, opts.Depth)` when `--tree` is on (NOT `opts.Depth+1` — that would retain one hidden level beyond display). For `--tree --depth=0`, `RenderDepth` = 1 (the `max(1, …)` normalization keeps operand-root leaves intact for the histogram pass; the tree renderer's depth=0 branch then refuses to iterate them — slightly wasteful but correct).
- **End-to-end test coverage:** golden-file tests for tree output (with and without `--bars`, with and without `--top`) — comparisons strip the elapsed-time footer suffix via a deterministic helper; per-histogram fixture round-trip (oracle predicts post-dedup bucket counts via `PredictWithHisto`); JSON `histograms` schema round-trips through `StripVolatile`; bit-identity matrix extended with `--bars`, `--tree --depth=3`, and `--histo=all` (all orthogonal — display only or pure-data with deterministic JSON layout).

Out of scope (Phase 4 or later):

- Linux fast path (`internal/walk/linux`), `--walker=auto|linux|stdlib` — **Phase 4**.
- io_uring backend — **Phase 5**.
- Bench harness; throughput benchmarks against `du`.
- Per-component `..` existence verification (still a Phase 1 deviation; `filepath.Clean` remains lexical).
- Restoring `-h, --human` shorthand binding. SPEC § 5 lists `-h, --human`; Phase 1 carried `-h ↔ --help` (Cobra default) and Phase 2 deferred again. **Phase 3 continues the deviation** for the same reason: `--human` is the default mode and rarely typed; rebinding cobra's `-h` is brittle. Decision deferred to Phase 4+ or until user feedback complains. CHANGELOG records the carry-forward.
- Additional histogram types beyond size/ext/tree (e.g. `--histo=mtime`, `--histo=owner`). Out of scope unless user feedback demands.
- Histogram CSV / TSV export. JSON is the structured format; text output is for humans.
- **Hierarchical JSON variant** (a `tree` field in JSON output reflecting the indented structure). JSON's `entries` field stays the existing flat sorted list per SPEC § 9.4; `--tree` is silently ignored when `--json` is also set. Adding a hierarchical variant would be a schema v2 break — deferred.
- Color in tree branch characters. The `─├└` glyphs render uncolored regardless of `--color`; only the SIZE column is colorized (consistent with flat mode).
- Color in histogram blocks. Same rule — SIZE column only.
- `--bars` width customization (e.g. `--bars=10`). Bar width is hardcoded to 6 cells. SPEC § 9.1 shows `█████░` (6 cells); we ship that. Optional knob deferred.
- Histogram block ordering customization. Order is fixed: `size → ext → tree`. Optional knob deferred.
- **Top-20 extension truncation in the text renderer** is a Phase 3 design choice; JSON output emits all extensions (machine consumers shouldn't be silently truncated). Tunable cap deferred.

This file stays in-tree permanently as a historical record of the Phase 3 plan.

---

## 2. Repo bootstrap

`/home/sean/aix/dude` is on `master` with Phase 2's final commit (`5c67454` "Phase 2 M10 fixup: codex review fixes"). Phase 3 work may happen on `master` (small commits) or on a feature branch — operator's call.

Verify before starting:
```sh
cd /home/sean/aix/dude
git status                  # clean working tree
git log --oneline -3        # expect: Phase 2 M10 fixup + M10 + M9 fixup
go build ./...              # green
make build fmt-check tidy-check vet test race lint   # green
./dude --version            # works
./dude /tmp                 # produces real output
./dude --json /tmp | jq '.entries | length'  # nonzero
```

Each milestone (§ 5) should be one commit; `make build fmt-check tidy-check vet test race lint` must pass at every milestone boundary.

**No new dependencies.** Phase 3 uses only stdlib (`sort`, `strings`, `unicode/utf8`, `path/filepath`) for everything. Tree-branch glyphs are literal UTF-8 strings; bar glyphs are `█` (U+2588) and `░` (U+2591). The Phase-2 dep set (`cobra`, `doublestar/v4`, `progressbar/v3`, `goleak`) is unchanged.

---

## 3. Directory layout (additions / changes)

```
.
├── PHASE_3.md                  ← this file (new)
├── CHANGELOG.md                ← updated in M6
└── internal/
    ├── histo/
    │   ├── doc.go              ← Phase 0 stub; replaced in M1
    │   ├── histo.go            ← new — Size/Ext/Tree accumulators + Set type
    │   └── histo_test.go       ← new
    ├── reduce/
    │   ├── reducer.go          ← extended: ReducerOptions.Histo, Result.Histo, Phase B hooks
    │   └── reducer_test.go     ← extended: per-histogram round-trip
    ├── render/
    │   ├── tree.go             ← new — indented depth-bounded renderer
    │   ├── tree_test.go        ← new — golden-file tests (with elapsed-strip helper)
    │   ├── bars.go             ← new — Unicode bar formatter
    │   ├── bars_test.go        ← new
    │   ├── flat.go             ← extended: optional bar column
    │   ├── flat_test.go        ← extended (bar column on/off)
    │   ├── histo.go            ← new — histogram block renderer (text)
    │   ├── histo_test.go       ← new
    │   ├── json.go             ← extended: histograms field (text-only emit)
    │   └── json_test.go        ← extended: histograms-present test + StripVolatile + fuzz
    └── testfix/
        ├── fixture.go          ← Oracle.PredictWithHisto + bit modifier (Tree no-op on oracle)
        └── fixture_test.go     ← extended per-fixture coverage
└── cmd/dude/
    ├── main.go                 ← new flags wired (--tree, --depth, --bars, --histo)
    ├── main_test.go            ← extended (flag parse tests)
    └── e2e_test.go             ← extended (tree golden, histo round-trip, bit-identity)
```

Phase 1's `internal/errs/` remains a `doc.go` stub. No new top-level packages.

---

## 4. File-by-file

This section gives the **intent and contract** for each Phase 3 file change. The full implementation derives from SPEC.md.

### 4.1 `internal/histo/histo.go`

New file. Three accumulators + a `Set` carrier.

```go
// Package histo holds the size-bucket, per-extension, and depth/fanout
// histogram accumulators. Each is updated inside the Reducer (no separate
// goroutines, no sync.Map). See SPEC.md § 6.6 and § 9.3.
//
// AIDEV-NOTE: Histograms are reducer-internal state — never mutated from
// the walker. A disabled histogram (nil pointer) is a no-op everywhere.
// All Add* methods are guarded by nil-receiver checks so the reducer can
// call them unconditionally without branching on enabled-ness.
package histo

import (
    "path/filepath"
    "strings"
)

// SizeBucket enumerates the fixed byte-count buckets (SPEC § 6.6 + Phase 3
// design choice for right-exclusive boundaries).
type SizeBucket int

const (
    Bucket0_1KiB SizeBucket = iota         // [0, 1<<10)
    Bucket1_10KiB                          // [1<<10, 10<<10)
    Bucket10_100KiB                        // [10<<10, 100<<10)
    Bucket100KiB_1MiB                      // [100<<10, 1<<20)
    Bucket1_10MiB                          // [1<<20, 10<<20)
    Bucket10_100MiB                        // [10<<20, 100<<20)
    Bucket100MiB_1GiB                      // [100<<20, 1<<30)
    Bucket1_10GiB                          // [1<<30, 10<<30)
    Bucket10GiBPlus                        // [10<<30, ∞)
    NumSizeBuckets
)

// Size holds count + accounted bytes per bucket. The reducer applies
// the full leaf-inclusion predicate before calling AddFile:
//   include iff Leaf.Files > 0 && (!opts.Shallow || Leaf.Parent.Depth == 0)
// The Files>0 component picks owners under default dedup (every sighting
// under -l); the shallow component restricts to operand-root direct
// children so Σ size.bucket.count matches shallow totals.files exactly.
// Under these predicates, Σ size.bucket.count == totals.files in ALL
// four combinations of -l × --shallow. See PHASE_3.md § 4.2.2 for the
// reducer hook that owns the predicate.
type Size struct {
    Counts [NumSizeBuckets]int64
    Bytes  [NumSizeBuckets]int64
}

// AddFile classifies a single accounted leaf into its bucket. Caller must
// apply the full leaf-inclusion predicate (Files>0 AND optional shallow
// gate) before calling — see the Size type comment above and PHASE_3.md
// § 4.2.2.
// AIDEV-NOTE: The inclusion predicate is enforced in the reducer, not
// here; AddFile takes any non-negative byte count and classifies it.
// Zero-byte values still land in Bucket0_1KiB by construction — useful
// for -l runs where every sighting (including zero-byte files) gets
// counted.
func (s *Size) AddFile(bytes int64) {
    if s == nil { return }
    b := classifyBucket(bytes)
    s.Counts[b]++
    s.Bytes[b] += bytes
}

func classifyBucket(n int64) SizeBucket { /* right-exclusive boundary checks */ }

// Ext holds per-extension stats.
type Ext struct {
    Stats map[string]*ExtStat
}

type ExtStat struct {
    Ext   string  // lowercased, dot-stripped, capped at last 8 ASCII chars; "" = no ext
    Count int64
    Bytes int64
}

// AddFile classifies a single regular file by basename. Caller must
// apply the full leaf-inclusion predicate first:
//   include iff Kind == KindFile && Leaf.Files > 0 &&
//               (!opts.Shallow || Leaf.Parent.Depth == 0)
// See PHASE_3.md § 4.2.2 for the reducer hook that owns the predicate.
//
// AIDEV-NOTE: Lazy-init of e.Stats — the constructor contract is that
// New() or zero-value `&Ext{}` are both valid; AddFile allocates the map
// on first use. This avoids requiring callers to remember a separate
// constructor and prevents the "natural zero-value &Ext{} panics on
// first file" bug.
//
// AIDEV-NOTE: Extension extraction: lower → strip leading dot → truncate
// to last 8 ASCII chars. ".tar.gz" → "gz" (filepath.Ext returns ".gz" —
// stdlib behavior, multi-segment exts collapse to the final segment).
// Last-8 is more discriminating than first-8 for synthetic names; the
// 8-char cap matches SPEC § 6.6's "capped at 8 chars."
func (e *Ext) AddFile(basename string, bytes int64) {
    if e == nil { return }
    if e.Stats == nil {
        e.Stats = make(map[string]*ExtStat)
    }
    key := extKey(basename)
    s := e.Stats[key]
    if s == nil {
        s = &ExtStat{Ext: key}
        e.Stats[key] = s
    }
    s.Count++
    s.Bytes += bytes
}

func extKey(basename string) string { /* lower + strip + truncate last 8 */ }

// FanoutBucket is the Phase 3 4-bucket fanout split. SPEC § 9.3's
// worked example shows the `≥100` "trouble spot" bucket explicitly;
// Phase 3 contracts the surrounding 0/1-9/10-99 buckets to give the
// histogram useful detail at low fanouts.
// 0, 1-9, 10-99, >=100. The trouble-spot annotation in the renderer
// fires on the >=100 row when its count is positive.
type FanoutBucket int

const (
    Fanout0 FanoutBucket = iota    // exactly 0 (empty dir)
    Fanout1_9                       // 1..9
    Fanout10_99                     // 10..99
    Fanout100Plus                   // >=100
    NumFanoutBuckets
)

// Tree holds counts by directory depth and by child-count bucket.
type Tree struct {
    DepthCounts  [64]int64
    FanoutBuckets [NumFanoutBuckets]int64
}

// AddDir records a single directory's depth + fanout. Caller must
// pre-filter: only Phase-B.1 owner dirs reach AddDir under default dedup;
// every sighting reaches AddDir under -l (PHASE_3.md § 4.2.3).
func (t *Tree) AddDir(depth int, fanout int) {
    if t == nil { return }
    if depth < 0 { depth = 0 }
    if depth > 63 { depth = 63 }
    t.DepthCounts[depth]++
    t.FanoutBuckets[fanoutBucket(fanout)]++
}

func fanoutBucket(n int) FanoutBucket { /* 0 → Fanout0, 1-9 → Fanout1_9, … */ }

// Set carries the enabled histograms. Nil fields = disabled.
type Set struct {
    Size *Size
    Ext  *Ext
    Tree *Tree
}

// Enabled returns the set of histogram IDs that are non-nil (used by
// the renderer to decide which blocks to emit, and by the JSON renderer
// to populate the histograms field). Stable order: size, ext, tree.
func (s *Set) Enabled() []string { /* */ }
```

Tests cover: bucket boundaries (exact `1024 → Bucket1_10KiB`, exact `10240 → Bucket10_100KiB`, etc.); extension extraction (`"foo.tar.gz" → "gz"`, `"foo" → ""`, `".bashrc" → ""`, last-8 truncation behavior on long synthetic names); fanout buckets (`0 → Fanout0`, `1 → Fanout1_9`, `9 → Fanout1_9`, `10 → Fanout10_99`, `99 → Fanout10_99`, `100 → Fanout100Plus`, `5000 → Fanout100Plus`); depth clamping at 63; nil-receiver safety on all `Add*` methods.

`AIDEV-NOTE:` in `extKey` on last-8 truncation (suffix is more discriminating). Also on `filepath.Ext` returning the **last** `.`-suffix (`.tar.gz → ".gz"`, NOT `.tar.gz`) — intentional alignment with stdlib.

### 4.2 `internal/reduce/reducer.go`

Three surgeries:

#### 4.2.1 `ReducerOptions.Histo` field + `Result.Histo` field

```go
type ReducerOptions struct {
    // ... existing fields ...
    Histo *histo.Set  // nil = no histograms (cost-free)
}

type Result struct {
    // ... existing fields (Roots, Totals, Interrupted) ...
    Histo *histo.Set  // nil unless ReducerOptions.Histo was non-nil; same pointer.
}
```

The reducer publishes `result.Histo = r.opts.Histo` at the top of result-construction so the renderer (and JSON path) can read it without re-plumbing. Same pointer, not a copy — the renderer only reads. (No mutation contention; the reducer's Phase A/B writes have completed by the time the renderer runs.)

#### 4.2.2 Phase B per-leaf hook (size + ext, owners only, shallow-aware)

After Phase B.2 sets `Leaf.Bytes` and `Leaf.Files`, increment histograms **only for leaves with `Leaf.Files > 0`** — that's the owner under default dedup, or every sighting under `-l`. Dedup-loser leaves render with 0 files/0 bytes in the flat/tree output and have no presence in histograms either.

**Under `--shallow` the hook tightens further** to only count leaves attached to operand roots (`s.Leaf.Parent.Depth == 0`). This matches the shallow `Totals.Files` aggregation (reducer's shallow branch sums only per-root `OwnFiles`, which counts only direct-child leaves of operand roots). Without this tightening, `Σ size.bucket.count > result.totals.files` under `--shallow` for any fixture with deeply-nested leaves. The matching gate keeps `Σ size.bucket.count == result.totals.files` (count-conservation) in BOTH shallow and non-shallow modes.

Hook lives **inside** `phaseB2`, gated on the post-attribution state:

```go
// In phaseB2, immediately after the if r.opts.CountLinks {...} else {owner-only} block,
// for each sighting that ended up with Files > 0:
if r.opts.Histo != nil && s.Leaf.Files > 0 {
    // Shallow gate: under shallow mode, totals.Files is aggregated only
    // from operand-root.OwnFiles; deep leaves don't contribute to totals
    // and must not contribute to histograms either.
    if r.opts.Shallow && (s.Leaf.Parent == nil || s.Leaf.Parent.Depth != 0) {
        continue
    }
    r.opts.Histo.Size.AddFile(s.Leaf.Bytes)
    if s.Leaf.Kind == model.KindFile {
        r.opts.Histo.Ext.AddFile(s.Leaf.Name, s.Leaf.Bytes)
    }
}
```

The hook fires:
- **Under default dedup, non-shallow:** once per leaf-inode (owner sighting has Files=1; losers have Files=0).
- **Under `-l`, non-shallow:** for every leaf sighting (each gets Files=1).
- **Under default dedup, `--shallow`:** once per leaf-inode AND only if the leaf is a direct child of an operand root.
- **Under `-l`, `--shallow`:** for every leaf sighting AND only if the leaf is a direct child of an operand root.

This matches `result.totals.files` exactly in all four cases, by construction.

`AIDEV-NOTE:` on the leaf-histogram gate: `Files > 0` is the **base predicate** for "this leaf contributes to size/ext"; under `--shallow` the gate ALSO requires `Parent.Depth == 0`. The full predicate is `Files > 0 && (!Shallow || Parent.Depth == 0)`. Dedup-loser rows are still rendered by flat/tree (as 0-byte rows, preserving the operand list per SPEC § 3.3); the histograms skip them. This is intentional divergence: the renderer's job is to preserve operand visibility; the leaf histograms' job is to describe the file-count and file-byte distribution that matches `totals.files`, which would be inflated by counting losers or — under shallow — by counting deep leaves.

`AIDEV-NOTE:` on `tree` (dir-level histogram) NOT sharing this gate: the tree histogram is updated in a separate dir-traversal pass (§ 4.2.3), keyed off Phase B.1's directory owners, not leaf `Files` state. `--shallow` does not gate the tree histogram — it describes the walked directory shape, not the leaf-rendering scope.

#### 4.2.3 Tree-histogram pass (post-Phase-B, pre-Phase-C, pre-leaf-prune)

A new private method `r.phaseBHistoTree()` runs **between** `r.computeAttributedTo()` and `r.dirInodes = nil` / `r.leafInodes = nil` / `r.pruneLeaves()`. At that point all three pieces of state we need are intact:

1. `r.dirInodes` — we read each owner's `Sightings` to pick the lex-min owner (under default) or iterate every sighting (under `-l`).
2. `DirNode.Leaves` — not yet pruned, so `len(node.Leaves)` is the true post-Phase-A leaf count.
3. `DirNode.Children` — already wired during Phase A; never pruned.

```go
// Updated reducer.Run lifecycle (PHASE_3.md § 4.2.3):
r.computeAttributedTo()
r.phaseBHistoTree()          // NEW — must run before dirInodes drop & pruneLeaves
r.dirInodes = nil
r.leafInodes = nil
r.pruneLeaves()
// Phase C unchanged.
```

The pass:

```go
func (r *Reducer) phaseBHistoTree() {
    if r.opts.Histo == nil || r.opts.Histo.Tree == nil {
        return
    }
    for _, rec := range r.dirInodes {
        if len(rec.Sightings) == 0 { continue }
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
```

`AIDEV-NOTE:` on placement — the pass MUST run before `dirInodes` is dropped (so owner selection has the same lex-tiebreak as Phase B.1) and before `pruneLeaves` (so fanout reflects pre-pruning state). Putting it inside Phase B.1's loop would also work but would tangle two concerns; the dedicated method is clearer. The pass is O(n) over dir-inodes, same complexity as Phase B.1.

**Required model addition: `DirNode.Depth`**. `model.DirNode` (types.go:199) currently has no `Depth` field — only `DirBatch.Depth` and `DirJob.Depth` carry it on the wire. The histogram pass needs `s.Node.Depth` to call `Histo.Tree.AddDir(depth, fanout)`, and the shallow leaf-gate (§ 4.2.2) needs `s.Leaf.Parent.Depth == 0`. M3 adds:

1. `Depth int` field on `model.DirNode`.
2. Reducer's Phase A creation site (`phaseA` in reducer.go) sets `node.Depth` at the same place `DirNode` is constructed: for batches at `Depth=0` (root creation via `RootDescriptor`), `node.Depth = 0`; for non-root batches, `node.Depth = batch.Depth` (already on the wire).
3. (Optional cleanup, deferred unless trivial:) `pruneLeavesRecur` currently takes `depth` as a parameter — could read `n.Depth` directly. Not load-bearing for Phase 3.

This is a small but real API change to the model package — surfaced here so M3 picks it up rather than M4 hitting a missing field. The change is backward-compatible (a new field defaulting to 0 doesn't affect existing readers).

`AIDEV-NOTE:` on the depth wiring being threaded from `DirBatch.Depth` (already set by the walker) into the new `DirNode.Depth` at node creation time — no recomputation, single source of truth.

### 4.3 `internal/render/bars.go`

New file. Pure formatter.

```go
package render

import (
    "strings"
    "unicode/utf8"
)

// BarWidth is the fixed bar column width in glyphs (PHASE_3.md § 1).
// SPEC § 9.1 shows the same width in worked examples. Not user-tunable
// in Phase 3.
const BarWidth = 6

// fullCell / lightCell glyphs. UTF-8 multi-byte — render to terminals as
// 1 column each on TTYs that honor East Asian Width tables. Worst-case
// degenerate terminals may render them at half-width; documented limitation.
const (
    fullCell  = "█"  // U+2588
    lightCell = "░"  // U+2591
)

// Bar returns the BarWidth-glyph bar for value n against scaleMax. n/scaleMax
// = full ratio; floor(ratio * BarWidth) cells are full, the rest are light.
// scaleMax == 0 returns all-light (so an all-zero section's column still
// renders as a placeholder rather than empty space).
func Bar(n, scaleMax int64) string {
    if scaleMax <= 0 || n <= 0 {
        return strings.Repeat(lightCell, BarWidth)
    }
    if n > scaleMax {
        n = scaleMax
    }
    full := int((n * int64(BarWidth)) / scaleMax)
    if full > BarWidth {
        full = BarWidth
    }
    return strings.Repeat(fullCell, full) + strings.Repeat(lightCell, BarWidth-full)
}

// PadBar pads/truncates an already-formatted bar string to BarWidth glyphs.
// Helper for callers that mix bar/no-bar rows in the same column.
func PadBar(s string) string { /* utf8.RuneCountInString check */ }
```

Tests cover: ratio 0 → all-light; ratio 1 → all-full; ratio 0.5 → 3 full + 3 light; n > scaleMax clamps; scaleMax == 0 returns all-light; bars are exactly BarWidth runes wide (verified via `utf8.RuneCountInString`); UTF-8 byte length is `6 * 3 = 18 bytes` per bar (sanity check for the layout code).

`AIDEV-NOTE:` on the floor (rather than round) — floor matches `du --bars`-style behavior where a 0.99-of-max row shows 5/6 full (one short of all-full) so the visual "this is not THE biggest" cue is preserved. Round would give 6/6 for anything ≥ 0.917 of max, which collapses near-max rows into the same visual class.

### 4.4 `internal/render/flat.go` (extension)

Add `Bars bool` to `FlatOpts`. When set, each rendered row carries a 6-glyph bar column **between SIZE and PATH**:

```
SIZE      BAR     PATH
12.3 GiB  █████░  /var/lib/docker
 4.1 GiB  ██░░░░  /var/log
```

Implementation:

1. Add `Bars bool` to `FlatOpts`.
2. Header becomes `"SIZE  BAR     PATH"` when `Bars` is on (extra `"BAR     "` between `"SIZE  "` and `"PATH"`; the trailing 2 spaces preserve column alignment); unchanged otherwise.
3. **Per-section scaling**: compute `sectionMax := max(row.Bytes for row in rendered rows)` *after* sort + `--top N` truncation (so the displayed rows determine the scale). For non-directory roots the single leaf row trivially scales to itself (full bar).
4. `renderRow` prepends the bar (when `Bars`) between the formatted SIZE and the PATH. The bar itself is **not** colorized regardless of `--color` (only SIZE is colored — consistent with Phase 2 § 4.9 contract).
5. The footer is unaffected — it has no bar.

Bit-identity test: `--bars` is orthogonal to JSON (JSON ignores bars), so the bit-identity matrix gains `--bars` as a Phase 3 entry. The text bar-column changes; the stable-subset JSON does not.

`AIDEV-NOTE:` on per-section scaling — a multi-operand run with vastly different operand sizes (`dude /etc /var/lib/docker`) shouldn't flatten `/etc`'s rows to zero just because `/var/lib/docker` is 1000× bigger. Each section's bars are an in-section relative comparison; the absolute size is in the SIZE column.

### 4.5 `internal/render/tree.go`

New file. Indented-tree renderer for `--tree`. **Operand rows are sized lines** matching SPEC § 9.2 exactly — NOT unsized `<operand>:` headers.

```go
package render

import (
    "fmt"
    "io"
    "strings"
    "time"

    "github.com/jafo/dude/internal/model"
    "github.com/jafo/dude/internal/reduce"
)

// TreeOpts mirrors FlatOpts plus tree-specific knobs.
type TreeOpts struct {
    ApparentSize bool
    UnitsMode    units.Mode
    TopN         int
    Sort         SortOpts
    Color        ColorMode
    StdoutIsTTY  bool
    Bars         bool
    Depth        int   // 0 = operand row only, no descendants
}

// Tree writes the tree output (SPEC § 9.2).
//
// Layout:
//
//   - Each operand renders as a SIZED row: "SIZE  [BAR]  /operand/path"
//     (matches SPEC § 9.2 worked example: "12.3 GiB  /var/lib/docker").
//   - Direct children of the operand: "├── SIZE [BAR] NAME" for all but
//     the last; "└── ..." for the last. Children sort under the operand
//     row by SortOpts.
//   - Grandchildren and below: prefix carries "│   " / "    " per ancestor
//     branch.
//   - --depth N: render up to N levels of children below the operand row.
//     --depth=0 renders ONLY the operand row (one line per operand).
//     Children at depth N+1 are dropped silently (their bytes are still
//     accounted in the parent's row).
//   - --top N: applied per node (each subtree's direct children are
//     truncated to top N). Truncated nodes contribute their bytes to
//     the parent (no separate "(... N more)" line).
//   - Leaves render at the leaf depth they belong to.
//   - Footer same as flat: divider + totals + elapsed.
func Tree(w io.Writer, result *reduce.Result, opts TreeOpts, startedAt time.Time) error
```

Implementation notes:

1. **Operand row (directory root)**: render as a sized row (NOT a header). Format:
   ```
   <padded-size>  [<bar>  ]<operand-path>
   ```
   Same format as flat-mode rows; only the indentation rules below differ.
2. **Operand row (non-directory root: file / symlink-not-followed / special)**: per SPEC § 6.8, a non-directory operand has a synthetic root `DirNode` with empty `Children` and `Leaves` holding exactly one `LeafResult`. The tree renderer **detects this shape** (`info.Spec.Kind != model.KindDir` OR `len(node.Children) == 0 && len(node.Leaves) == 1 && node.Spec was non-dir`) and renders **only the single leaf row** at the operand's `LeafResult.FullPath` — no enclosing operand header, no descent, identical to flat-mode's `renderLeafRootSection`. The single row IS the operand. Add an explicit test (`TestE2E_TreeFileAsOperand`) ensuring the leaf doesn't render twice (once as operand row, once as child).
3. **`--depth=0` (directory root)**: render the sized operand row, then return. No descendants.
4. **Prefix strings**: pre-render parent's prefix as a single string and pass it down. Branch chars: `├── ` (mid-child), `└── ` (last child), continuation `│   ` (parent had more children), space-continuation `    ` (parent was last). UTF-8: 4 visible columns per prefix segment.
5. **`--top N` interaction**: applied at each node's child list (sorted) — same as flat. The renderer descends only into the top-N rows; truncated rows don't render even as a "..." placeholder. Bytes are still in the parent's totals (the reducer accounted them).
6. **Bars**: per-node scaling for children. `childSectionMax = max(child.Bytes for child in topN(sorted(node.Children + node.Leaves)))`. Same per-section concept as flat, but the "section" is now a single tree node's child list. **Operand-row bars are special-cased**: the operand row itself always renders as a **full bar** when its `Bytes > 0` and as the all-light bar when `Bytes == 0`. This is a Phase 3 rendering convention (not a mathematical claim — under `--shallow`, the operand row's `Bytes` doesn't include rollup, so it could be smaller than some child; the convention still emits a full bar for visual anchoring). Rationale: without the special-case, an empty operand with nonzero self-bytes (no children) would have `childSectionMax == 0` and render as all-light despite being a positive-bytes row; conversely, a non-empty rolled-up operand might pin the children's bar scale unnecessarily. The convention sidesteps both ambiguities.
7. **Color**: SIZE column colorized per `--color` mode (consistent with flat); branch chars uncolored.
8. **Under `--shallow`**: the reducer's `copyOwnToTotal` pass populates `Node.Bytes`/`Files` from `OwnBytes`/`OwnFiles`. Tree renderer reads `Node.Bytes`/`Files` unchanged — each row shows its **directory self-bytes + directly-owned leaf bytes** (per § 1's `--tree --shallow` clarification: `OwnBytes` = dir self-bytes from Phase B.1 + sum of owner-leaf bytes from Phase B.2 for direct children). No rollup into the row's value; visually each row stands alone. No special-case code beyond reading `Node.Bytes`/`Files`.
9. **Cancellation**: if `result.Interrupted`, the tree may have missing subtrees (their Phase A batches never arrived). The tree renderer descends into nodes that the reducer registered (i.e. nodes the renderer can reach via `node.Children`) without an extra "is-walked" predicate — empty-but-walked directories are rendered as 0-byte rows the same way they are in flat mode. **Unwalked subtrees simply don't exist in `node.Children`** (their `DirNode` was never created because no `DirBatch` ever arrived); they leave no trace in the tree. The interrupted footer signals partial state; per-row presence reflects what the reducer actually built.

**Golden tests** live in `testdata/tree/*.txt`. Inputs come from existing fixtures; outputs are committed to the repo. Because flat/tree footers include `· %.2fs` elapsed time, the golden comparison **strips the elapsed-time suffix** before comparing: a helper `stripElapsed(s string) string` uses a precompiled regex (`· \d+\.\d+s`) to remove the token. The rest of the output (including `(interrupted)` markers when applicable) compares byte-identical. Add a `-update` flag (Go test convention) to regenerate goldens when intentional changes are made.

`AIDEV-NOTE:` on prefix strings being built by concatenation rather than via fmt — the prefix is in the hot rendering path; allocation per row should be minimal. Pre-render parent prefixes and pass them down by value.

`AIDEV-NOTE:` on the `stripElapsed` helper being centralized in `tree_test.go` (and also used by any new flat golden tests) — non-deterministic time tokens are the only output volatility for goldens; everything else is bit-stable.

### 4.6 `internal/render/histo.go`

New file. Histogram block renderer.

```go
package render

import (
    "fmt"
    "io"
    "sort"

    "github.com/jafo/dude/internal/histo"
    "github.com/jafo/dude/internal/units"
)

// HistoOpts tunes histogram block rendering.
type HistoOpts struct {
    UnitsMode units.Mode  // honor --si / --bytes for the right-column bytes display
    Color     ColorMode
    StdoutIsTTY bool
}

// Histograms writes each enabled histogram as a block to w. Order: size, ext,
// tree. Returns early on first I/O error.
func Histograms(w io.Writer, set *histo.Set, opts HistoOpts) error

func renderSize(w io.Writer, h *histo.Size, opts HistoOpts) error  // 9 bucket rows
func renderExt(w io.Writer, h *histo.Ext, opts HistoOpts) error    // top-20 extensions (Phase 3 cap)
func renderTree(w io.Writer, h *histo.Tree, opts HistoOpts) error  // depth + fanout
```

Layout (Phase 3 contract; the `≥100` "trouble spot" annotation is SPEC § 9.3's explicit example, the other three buckets are Phase 3's elaboration around it):

```
File size distribution (1,204,332 files, 17.6 GiB):
  <1 KiB         412,109  ███████████░░░░░░░░  0.3 GiB
  1–10 KiB       298,221  ████████░░░░░░░░░░░  1.2 GiB
  ...

Top extensions (showing 20 of 47):
  .log           54.2%   9.5 GiB   312,002 files
  .gz            22.1%   3.9 GiB    18,442 files
  (none)          8.4%   1.5 GiB    81,330 files
  ...

Tree shape:
  depth 0       1 dirs
  depth 1      18 dirs
  ...
  fanout 0     412 dirs
  fanout 1–9  9,103 dirs
  fanout 10–99 4,221 dirs
  fanout ≥100    485 dirs   ← potential trouble spots
```

Per-block scaling rules:
- **Size histogram bar column**: `barWidth = 20`, scaled to the bucket with the largest `Counts` value. Bar glyphs match `--bars`'s set.
- **Ext histogram**: top 20 extensions by `Bytes` descending; tiebreak by extension name ascending. If more than 20 exist, show `(showing 20 of N)` in the header. Empty ext (`""`) renders as `(none)`.
- **Tree histogram**: depth rows: print every depth that has nonzero count, in ascending order. Fanout rows: print each of the 4 buckets in order `0`, `1-9`, `10-99`, `≥100`, omitting zero-count buckets. Header `Tree shape:`; the trailing "← potential trouble spots" annotation appears only on the `≥100` row when its count is positive.

Color: numeric columns and bar glyphs render uncolored (consistent with the Phase 2 "SIZE column only" rule). The `total` / `dirs` / `files` words and counts render in default terminal color.

`AIDEV-NOTE:` on the top-20 ext truncation being **renderer-only**, not in the accumulator. The accumulator tracks every extension; the renderer picks the top 20 for display. JSON output (§ 4.7) emits all extensions — machine consumers shouldn't be silently truncated.

`AIDEV-NOTE:` on the fanout-bucket set being the Phase 3 contract (consistent with SPEC § 9.3's worked example, which only spells out the `≥100` row). The 4-bucket split is fixed in Phase 3; adding a `1000`-and-above split or any other refinement would be a separate change.

### 4.7 `internal/render/json.go` (extension)

Add a `Histograms` field to the top-level JSON object when `--histo` is enabled. Source is `result.Histo` (added to `reduce.Result` in § 4.2.1).

```json
{
  "schema": 1,
  "roots": ["/var/log"],
  "started_at": "...",
  "elapsed_ms": ...,
  "totals": { ... },
  "entries": [ ... ],
  "histograms": {
    "size": {
      "buckets": [
        {"name": "<1 KiB",     "count": 412109, "bytes": 350441920},
        {"name": "1-10 KiB",   "count": 298221, "bytes": 1288490188},
        ...
      ]
    },
    "ext": {
      "stats": [
        {"ext": "log",   "count": 312002, "bytes": 10200000000},
        {"ext": "gz",    "count": 18442,  "bytes": 4187000000},
        {"ext": "",      "count": 81330,  "bytes": 1600000000},
        ...
      ]
    },
    "tree": {
      "depth": [1, 18, 220, ...],
      "fanout": {
        "0":      412,
        "1-9":    9103,
        "10-99":  4221,
        "100+":   485
      }
    }
  }
}
```

Schema rules:
- `histograms` field appears **only** when at least one histogram is enabled. Absent histograms → absent field — no `{"size": null, "ext": null, "tree": null}` placeholder. Machine consumers should `if h, ok := obj["histograms"]; ok && h != nil { ... }`.
- **JSON bucket names use ASCII** (`"1-10 KiB"`, `"100+"`); the **text renderer uses en-dash + ≥** (`"1–10 KiB"`, `"≥100"`) for human display. They are **intentionally different** — JSON optimizes for portability and grep-ability; the text renderer optimizes for human readability. This is a Phase 3 design choice; both are internally stable across reruns.
- Ext list: **all** extensions, sorted by Bytes desc then ext asc. (Renderer truncates to 20; JSON does not.)
- Tree `depth` is an array indexed by depth (length = highest-occupied depth + 1, no trailing zeros). Tree `fanout` is an object with string keys matching the 4 Phase-3-contract buckets (SPEC § 9.3 defines `≥100`; the other three are Phase 3's elaboration) in ASCII form: `"0"`, `"1-9"`, `"10-99"`, `"100+"`.
- The `histograms` field is **part of schema v1** — SPEC § 9.4's "present only if requested" wording covers this. No schema version bump.

Stable-subset bit-identity (PHASE_2.md § 4.7 contract): the `histograms` field is fully deterministic — once enabled, its content is a pure function of the FS state and the dedup tiebreak. `StripVolatile` strips only `started_at` / `elapsed_ms` from the top level; histograms pass through unchanged.

`AIDEV-NOTE:` on the ext-list ordering — JSON consumers want stable iteration; the (Bytes desc, ext asc) order matches the renderer's primary sort. Renderer truncation is presentational only; the data is always full in JSON.

`AIDEV-NOTE:` on JSON-vs-text bucket-name divergence (`"100+"` vs `"≥100"`). Intentional: JSON consumers may regex on bucket names; ASCII avoids encoding surprises. Documented; tests assert both forms.

### 4.8 `cmd/dude/main.go`

Add the Phase 3 flags:

```go
rootCmd.Flags().BoolVar(&rootOpts.tree, "tree", false, "Tree output (indented hierarchy)")
rootCmd.Flags().IntVar(&rootOpts.depth, "depth", 3, "Max depth for tree output (default 3)")
rootCmd.Flags().BoolVar(&rootOpts.bars, "bars", false, "Inline size bars")
rootCmd.Flags().StringSliceVar(&rootOpts.histo, "histo", nil, "Append histogram block: size,ext,tree,all (repeatable)")
```

Wiring in `runDude`:

1. **Validate flags**:
   - `--depth N` must be `≥ 0`; else error + exit 1.
   - `--depth` was **explicitly set** but `--tree` is off → exit 1 with `"--depth is only meaningful with --tree"`. Detection uses `rootCmd.Flags().Changed("depth")` so the cobra default (3) doesn't trip the rejection.
   - `--histo` values must each be in `{size, ext, tree, all}`; else error + exit 1. `all` expands to `{size, ext, tree}`; duplicates collapse to one.
2. Compile the `--histo` set into a `*histo.Set` with the requested accumulators allocated; pass into `ReducerOptions.Histo`. Reducer surfaces it as `Result.Histo` for the renderer + JSON path.
3. **Renderer dispatch**:
   ```go
   if rootOpts.json {
       // JSON path: --tree is ignored (no hierarchical JSON in schema v1);
       // histograms attach when enabled.
       err = render.JSON(stdout, result, jsonOpts(rootOpts), startedAt)
   } else if rootOpts.tree {
       err = render.Tree(stdout, result, treeOpts(rootOpts), startedAt)
       if err == nil && result.Histo != nil {
           err = render.Histograms(stdout, result.Histo, histoOpts(rootOpts))
       }
   } else {
       err = render.Flat(stdout, result, flatOpts(rootOpts), startedAt)
       if err == nil && result.Histo != nil {
           err = render.Histograms(stdout, result.Histo, histoOpts(rootOpts))
       }
   }
   ```
4. **Leaf retention**: pass `RenderDepth = max(1, rootOpts.depth)` when `--tree`; else `1`. `pruneLeavesRecur` drops `node.Leaves` when `node.depth >= RenderDepth`. A leaf attached to a dir at depth K renders at depth K+1; for displayed depths up to N we want to keep leaves on dirs at depth ≤ N-1, i.e. `RenderDepth = N`. For `--tree --depth=0`, `max(1, 0) = 1` preserves operand-root Leaves for the histogram pass; the renderer's depth=0 branch ignores them anyway. **NOT `opts.Depth+1`** — that would retain one hidden level beyond display and waste memory.
5. **`--tree --shallow` is allowed** (no rejection). The reducer's existing `copyOwnToTotal` pass under `--shallow` populates `Node.Bytes`/`Files` so the tree renderer needs no shallow-aware branch.

`AIDEV-NOTE:` on `--tree` being ignored in JSON. JSON's `entries` field is a flat sorted list (per SPEC § 9.4); there's no hierarchical JSON variant in Phase 3. Adding one would be a schema v2 break. Users who want hierarchical JSON should call `dude` per-subtree.

`AIDEV-NOTE:` on `RenderDepth = depth` (NOT `depth+1`) — leaves at displayed depth N hang off dir-depth N-1 nodes; pruneLeaves keeps Leaves where `nodeDepth < RenderDepth`. The depth=0 case relies on the `max(1, …)` normalization (the reducer normalizes RenderDepth≤0 to 1) so operand-root Leaves survive long enough for the histogram pass.

### 4.9 `internal/testfix/fixture.go` (oracle extension)

The existing `type Mode int` with bit-modifier methods (`Shallow()`, `CountLinks()`, `Dereference()`, `Base()`) stays unchanged. The existing Phase 2 entry point is `Predict(operands []string, mode Mode) *ExpectedScenario` (fixture.go:359). Phase 3 adds non-boolean state (histogram subset) — those don't fit the bit-int — so we introduce a sibling type `OracleOpts` and a parallel entry point `PredictWithHisto` that mirrors the existing signature:

```go
// OracleOpts carries non-boolean prediction state. For boolean toggles
// (Shallow/CountLinks/Dereference/OneFS), use Mode bit modifiers; for
// histogram-set state, use this struct.
type OracleOpts struct {
    Mode     Mode
    HistoSet []string  // subset of {"size", "ext", "tree"}; empty = no histogram prediction
    // Note: --tree, --depth, --bars do NOT need oracle state — they affect
    // text rendering only, not the predicted accounting tree. Golden tree
    // tests compare subprocess text output directly (with elapsed-stripping).
}

// PredictWithHisto runs Predict + a histogram prediction pass when
// opts.HistoSet is non-empty. Returns the same *ExpectedScenario as
// Predict, plus the new Histo field populated to mirror reducer.Result.Histo.
// The operands parameter matches the existing Predict signature so the
// oracle can model overlapping-operand attribution (single-source-of-truth
// dedup with the reducer).
//
// AIDEV-NOTE: This is an independent reimplementation of the reducer's
// histogram updates (PHASE_3.md § 4.2.2 + § 4.2.3). The duplication is
// intentional — same pattern as Phase 1/2 oracle, where the oracle is a
// dual implementation that catches reducer bugs.
func (o *Oracle) PredictWithHisto(operands []string, opts OracleOpts) *ExpectedScenario { /* */ }

// Predict (existing, unchanged): backward compatible — callers that don't
// care about histograms keep using it.
func (o *Oracle) Predict(operands []string, mode Mode) *ExpectedScenario { /* unchanged */ }
```

`type ExpectedScenario` gets a new optional field:

```go
type ExpectedScenario struct {
    // ... existing fields ...
    Histo *PredictedHisto  // non-nil iff PredictWithHisto was called with non-empty HistoSet
}

type PredictedHisto struct {
    Size  *histo.Size       // bucket counts/bytes — same shape as histo.Size
    Ext   *histo.Ext        // map[ext]ExtStat
    Tree  *histo.Tree       // depth + fanout counts
}
```

The oracle's histogram logic mirrors the reducer's:
- For each accounted leaf where the oracle's predicted `Files > 0` (owner under default dedup; all sightings under `-l`): `Size.AddFile(bytes)`, `Ext.AddFile(name, bytes)` if `Kind == KindFile`. Under `Mode.IsShallow()`, restrict to leaves attached to operand roots (matching the reducer's shallow gate § 4.2.2).
- For each predicted dir-owner (post-Phase-B.1 lex-min, mirroring the reducer's `argminDirSighting`): `Tree.AddDir(depth, fanout)` where `fanout = predicted children count + predicted leaves count`. Under `Mode.IsCountLinks()`, every dir sighting contributes (matching the reducer's `-l` branch).

`AIDEV-NOTE:` on the API split: existing tests don't need to migrate (they call `Predict(operands, mode)` and get back an `*ExpectedScenario` with `Histo == nil`); new tests opt in via `PredictWithHisto(operands, opts)`. The `OracleOpts` struct is the extension point for any future non-boolean prediction state.

### 4.10 `internal/render/json_test.go` (extension)

Extend `FuzzJSONRender` to construct `*reduce.Result` instances with non-nil `Histo` fields populated from fuzzed inputs (random bucket counts, random extension strings, random depth/fanout entries). Assertions:
- `render.JSON` produces valid JSON.
- The output round-trips through `json.Unmarshal` into a generic `map[string]any`.
- `StripVolatile` (after stripping `started_at` / `elapsed_ms`) preserves byte-identity across two renderings of the same `*reduce.Result`.

`AIDEV-NOTE:` on the fuzz target now exercising the histograms path — without this, the new JSON field could regress without test coverage.

### 4.11 `cmd/dude/e2e_test.go` (extension)

Add:

1. **Tree golden tests**: per-fixture golden file under `testdata/tree/<fixture>.txt`. Each test calls `dude --tree --depth=N <fixture>` (where N is fixture-specific) in a subprocess; output is compared via the `stripElapsed` helper (regex-removes `· N.NNs`) byte-identical to the golden file. Update with a `-update` flag.
2. **Bars smoke**: `dude --bars /tmp/<fixture>` includes `█` or `░` glyphs in stdout; column alignment preserved; `--bars --color=never` produces no ANSI.
3. **Histo round-trips**: for each histogram (size, ext, tree), call `dude --histo=<id> --json /tmp/<fixture>` and assert the parsed JSON `histograms.<id>` matches the oracle's `PredictWithHisto` prediction byte-for-byte.
4. **Histo combinations**: `--histo=size --histo=ext` produces both; `--histo=all` produces all three; deduplication works (`--histo=size --histo=size` is identical to `--histo=size`).
5. **`--tree --shallow` smoke**: subprocess exits 0; tree output shows each row's own bytes (verified by oracle round-trip with `Mode.Shallow()`).
6. **`--depth` without `--tree` rejection**: subprocess exits non-zero with the documented error message.
7. **`--depth` validation**: `--tree --depth=-1` exits non-zero with the documented error message.
8. **Histogram count-conservation**: for every fixture run with `--histo=size` or `--histo=all` (the only modes where `histograms.size` appears in JSON), assert `Σ histograms.size.buckets[*].count == totals.files`. Tested under all four combinations of `-l` (on/off) × `--shallow` (on/off). The owners-only + shallow-aware gate (§ 4.2.2) guarantees this.
9. **Bit-identity matrix extended**: keep the 10 Phase 2 combos and add 3 Phase 3 entries:
   - Phase 1 baseline (4 combos): `[]`, `--bytes`, `--apparent-size`, `--bytes --apparent-size`.
   - Phase 2 additions (6 combos): `--shallow`, `--si`, `--sort=name`, `--sort=count`, `--reverse`, `--sort=name --reverse`. (Phase 2's shipped matrix is 10 = 4 baseline + 6; PHASE_2.md § 4.12 listed 9, but the implemented matrix added `--sort=name --reverse` per its own internal rationale.)
   - Phase 3 additions (3 combos): `--bars`, `--tree --depth=3`, `--histo=all`.
   = **13 orthogonal combos.**
   - `--bars` and `--tree --depth=3` change only text output; their JSON output is byte-identical to the bare-flags baseline (post-`StripVolatile`). `--histo=all` changes JSON (adds the histograms field) but is itself deterministic — the field round-trips bit-identically across reruns.
   - Updated counts: 16 fixtures × 13 combos × 10 reruns = **2,080 invocations**; per-(fixture,combo) baseline comparisons = 16 × 13 × 9 = **1,872** assertions.

### 4.12 `cmd/dude/main_test.go` (extension)

In-process tests for flag parsing and validation:

| Test | Assertion |
| --- | --- |
| `TestTreeFlagParses` | `--tree --depth=5` parses; opts.tree==true, opts.depth==5. |
| `TestBarsFlagParses` | `--bars` parses; opts.bars==true. |
| `TestHistoFlagParses` | `--histo=size --histo=ext` parses to `["size","ext"]`; `--histo=all` parses to `{"size","ext","tree"}` after expansion. |
| `TestHistoInvalidValue` | `--histo=foo` returns parse error. |
| `TestDepthRequiresTree` | `--depth=2` (no `--tree`) returns error + exit 1. |
| `TestDepthNegative` | `--tree --depth=-1` returns error + exit 1. |
| `TestTreeShallowAccepted` | `--tree --shallow` parses successfully; opts.tree==true, opts.shallow==true. |
| `TestHistoAllExpands` | After parse, the `*histo.Set` has Size/Ext/Tree all non-nil. |

---

## 5. Tasks (ordered into buildable milestones)

Each milestone is one commit; `make build fmt-check tidy-check vet test race lint` must pass at every milestone boundary.

### Milestone 1 — Histogram accumulators

- Implement `internal/histo/histo.go` (Size, Ext, Tree, Set) per § 4.1.
- Comprehensive unit tests: bucket boundaries, ext extraction (incl. 8-char cap and lowercasing), 4 fanout buckets, depth clamping, `nil`-safety on all `Add*` methods.
- No reducer integration yet — Phase 3 M1 ships only the package.

Verify: `go test ./internal/histo/... -race`. Smoke: `go doc ./internal/histo`.

### Milestone 2 — `--bars` in flat output

- Implement `internal/render/bars.go` per § 4.3.
- Extend `FlatOpts.Bars` + `internal/render/flat.go` per § 4.4.
- Tests: `bars_test.go` covers ratio math and width invariants; `flat_test.go` extended for bar-column-on rendering.
- CLI flag wired (`--bars`).
- Bit-identity matrix gains `--bars` (text differs; JSON unchanged).

Verify: `make test`. Smoke: `./dude --bars /tmp` shows the BAR column; `./dude --bars --color=never /tmp | head -5` has the column without ANSI.

### Milestone 3 — `--tree` rendering + `DirNode.Depth` model addition

- **Add `Depth int` field to `model.DirNode`** (types.go:199); populate at Phase A creation site in `reducer.phaseA` from `DirBatch.Depth` (for non-root batches) or `0` (for root). This is a backward-compatible addition — existing readers ignore the field; one new test (`TestDirNodeDepthPopulated`) walks a fixture and asserts depth matches the wire `DirBatch.Depth`.
- Implement `internal/render/tree.go` per § 4.5 (including `TreeOpts`).
- Wire `RenderDepth = max(1, opts.depth)` in `cmd/dude/main.go` and reducer config (NOT `opts.depth+1` — see § 4.5 / § 4.8).
- Add `stripElapsed` test helper (regex-strips `· N.NNs`) for golden-tree byte-comparison.
- Golden tests under `testdata/tree/<fixture>.txt` for at least 4 fixtures: `SmallFlatTree`, `OverlappingDirOperands`, `HardlinkAcrossDirs`, **`SymlinkAsOperand`** (file-as-operand case to lock in the non-directory-root single-row contract). `-update` regen flag.
- Tests: per-fixture tree round-trip; `--top N` truncation; `--depth=0` renders sized operand row only; `--depth=N+1` is byte-identical to `--depth=N` when N exceeds tree depth; **non-directory operand renders as single sized row, not header + duplicate child** (§ 4.5 step 2).
- CLI flag wired (`--tree --depth N`).
- CLI rejection logic: `--depth` without `--tree`, `--tree --depth=-1`.
- `--tree --shallow` smoke test (subprocess exits 0; tree shows directory-self-bytes-plus-direct-owned-leaves rows; oracle round-trip via existing `Predict(operands, mode.Shallow())` — M3 does NOT require the histogram oracle extension, which lands in M4 below).

Verify: `make test race`. Smoke: `./dude --tree --depth=3 /etc` shows indented tree starting from sized operand row; `./dude --tree --depth=0 /etc` shows only the operand row; `./dude --tree --bars /etc | head -10` shows bars in tree mode.

### Milestone 4 — Oracle histogram extension + reducer histogram hooks

This milestone introduces the oracle's histogram-prediction API **before** the reducer-side hooks land, so the reducer tests have something to round-trip against.

**Phase A — oracle API extension (testfix-only, no reducer changes yet):**

- Extend `internal/testfix/fixture.go` per § 4.9: add `OracleOpts`, `PredictedHisto`, `ExpectedScenario.Histo`, and `Oracle.PredictWithHisto(operands []string, opts OracleOpts) *ExpectedScenario`. Existing `Predict(operands, mode)` stays unchanged.
- Oracle's histogram-prediction logic mirrors the reducer's planned shape (§ 4.2.2 + § 4.2.3) but doesn't depend on the reducer having been wired yet — testable in isolation.
- Tests: per-fixture, call `PredictWithHisto` with each subset of `HistoSet`; verify `Histo` field populates correctly; verify backward-compat (`Predict(operands, mode)` still works).

**Phase B — reducer hooks (consumes the oracle from Phase A):**

- Extend `ReducerOptions.Histo` and add `Result.Histo` field per § 4.2.1.
- Phase B per-leaf hook (§ 4.2.2): owners-only gate (`s.Leaf.Files > 0`) with the additional `--shallow` gate (`s.Leaf.Parent.Depth == 0`); call `Histo.Size.AddFile` and (for `KindFile`) `Histo.Ext.AddFile`.
- New `phaseBHistoTree` pass per § 4.2.3: runs between `computeAttributedTo` and `dirInodes`/`leafInodes` clear + `pruneLeaves`.
- Tests: per-histogram fixture round-trip (oracle via `PredictWithHisto` vs reducer); under `--count-links` every sighting contributes; under default dedup losers don't contribute; under `--shallow` deeply-nested leaves are excluded.
- No CLI flag yet — set via test-only construction.

Verify: `make test race`. Smoke: in-test, `result.Histo.Size.Counts[Bucket10_100KiB]` matches the oracle's prediction on a known fixture, across all four `-l` × `--shallow` combinations.

### Milestone 5 — `--histo` flag + histogram block renderer + JSON `histograms`

- Implement `internal/render/histo.go` per § 4.6 (size + ext + tree blocks; Phase-3 4-bucket fanout split consistent with SPEC § 9.3's worked example).
- Extend `internal/render/json.go` per § 4.7 (`histograms` field, all-extensions list, ASCII bucket names).
- CLI flag wired (`--histo=...` with `all` expansion + dedup).
- (Oracle's `OracleOpts` / `PredictWithHisto` / `ExpectedScenario.Histo` already shipped in M4 — no testfix work here beyond exercising the existing API from new E2E tests.)
- E2E tests per § 4.11 (histo round-trips under both `-l` × `--shallow` matrix, combinations, JSON field present, count-conservation for `--histo=size`/`--histo=all` runs).
- Bit-identity matrix gains `--histo=all` (JSON `histograms` field is deterministic).

Verify: `make test race`. Smoke: `./dude --histo=size /tmp` prints the size block; `./dude --histo=all --json /tmp | jq '.histograms.size.buckets[0].count'` works.

### Milestone 6 — Phase 3 polish + DoD pass

- Extend `FuzzJSONRender` to cover histograms-present rendering (§ 4.10).
- Update `CHANGELOG.md`: "Phase 2 (released) / Phase 3 (in progress / released)".
- Run every DoD item in § 6 manually, including the interaction matrix (tree + bars + histo combinations).
- One pass through `grep -rn "AIDEV-" .` to confirm anchors are accurate, no stale references.
- Verify `./dude --help` lists all Phase 3 flags.
- Push, verify CI green.

---

## 6. Definition of Done

Each item must hold:

- [ ] `make build` produces `./dude` with all Phase 3 flags listed in `--help` (`--tree`, `--depth`, `--bars`, `--histo`).
- [ ] `make fmt-check tidy-check vet test race lint` all pass.
- [ ] Every Phase 1 and Phase 2 fixture **still** passes `Oracle.Predict` round-trip in disk and apparent modes. (Phase 3 must not regress earlier phases.)
- [ ] **`--bars`**: SIZE column rendered with 6-glyph bars; per-section scaling; zero-byte rows render `░░░░░░`; JSON output unaffected; `--bars --color=never` produces zero ANSI; UTF-8 byte length per bar is 18 bytes (`6 × 3`).
- [ ] **`--tree --depth N`**: each operand renders as a **sized row** matching SPEC § 9.2; indented descendants render under it; `--depth=0` renders ONE sized row per operand (no descendants); depth beyond the fixture is byte-identical (after `stripElapsed`) to depth at the fixture's max; `--top N` truncates per-node; bars work in tree mode; sort + reverse honored at each node.
- [ ] **`--depth` validation**: negative depth → exit 1; `--depth` explicitly set without `--tree` → exit 1; documented error messages on stderr.
- [ ] **`--tree --shallow`**: accepted (no rejection); each row shows its own-bytes-only (no rollup); oracle round-trip via `Mode.Shallow()` mirrors the reducer's `copyOwnToTotal` pass.
- [ ] **`--tree` in JSON**: silently ignored (JSON's `entries` is flat per SPEC § 9.4); test asserts `dude --tree --json` and `dude --json` produce byte-identical stable-subset JSON for every fixture.
- [ ] **`--histo=size`**: bucket counts and bytes match the oracle's `PredictWithHisto` prediction; bucket boundaries are right-exclusive; **owners-only inclusion** — dedup-loser leaves (Files=0) contribute nothing.
- [ ] **`--histo=ext`**: per-extension stats; non-files (dirs, symlinks, specials) excluded; case-insensitive grouping; last-8-ASCII-char cap on extension; `""` key catches no-extension files; owners-only inclusion (same gate as `size`).
- [ ] **`--histo=tree`**: depth counts and 4-bucket fanout counts (`0`, `1-9`, `10-99`, `≥100`) match the oracle; depth clamped at 63; each dir-inode counted once-per-owner (not once-per-sighting) under default dedup; `-l` makes every sighting count; fanout captured BEFORE leaf pruning (pre-`pruneLeaves` placement of the `phaseBHistoTree` pass).
- [ ] **`--histo=all`**: equivalent to `--histo=size --histo=ext --histo=tree` post-dedup of value lists; output order in both text and JSON is `size → ext → tree`.
- [ ] **`--histo` JSON field**: present only when `--histo` is enabled; bucket names are ASCII (`"1-10 KiB"`, `"100+"`); ext list is full (not top-20 truncated); tree depth is array, fanout is object with ASCII keys (`"0"`, `"1-9"`, `"10-99"`, `"100+"`); field is part of schema v1 (no version bump).
- [ ] **Histogram count-conservation**: `Σ histograms.size.buckets[*].count == result.totals.files` for every fixture, under every combination of `-l` (on/off) and `--shallow` (on/off). Counts are owners-only by construction; under `--shallow` the histogram hook tightens to direct-child-of-operand-root leaves only, matching shallow `totals.Files`. (Note: **no general byte-conservation invariant is promised**. Histograms describe the *file distribution*; `totals.bytes` follows SPEC § 3.1's accounting tree (leaf bytes + attributed dir self-bytes, rolled up under non-shallow or summed per-root under shallow). The two intersect when dir self-bytes happen to be zero (apparent-size mode treats dirs as 0 bytes per SPEC § 3.1; disk mode against fixtures whose dirs have `st_blocks == 0` — including pure file-as-operand inputs — also lands there), but the equality is a consequence of those inputs, not a guarantee. DoD makes no byte-equality claim.)
- [ ] **Histogram totals under `-l`**: every leaf and every dir sighting counted independently; histograms reflect the no-dedup view; count-conservation still holds against the `-l` totals (every owner has Files=1).
- [ ] **Histogram totals under `--shallow`**: deep-leaf sightings are excluded from histograms (matching shallow `totals.Files` semantics, see § 4.2.2 gate). `--shallow --histo=size` round-trips against `PredictWithHisto(operands, OracleOpts{Mode: m.Shallow(), HistoSet: ["size"]})`.
- [ ] **JSON `--si` invariance**: `dude --json --si --histo=all /tmp` is byte-identical (post-`StripVolatile`) to `dude --json --histo=all /tmp`. Histogram bytes stay raw `int64` (per schema v1 contract).
- [ ] **Golden tree outputs** committed under `testdata/tree/*.txt`; regenerable via `-update`; byte-identical assertions after `stripElapsed` is applied to both expected and actual.
- [ ] **Bit-identity** extended to 13 orthogonal combos:
   - Phase 1 baseline (4): `[]`, `--bytes`, `--apparent-size`, `--bytes --apparent-size`.
   - Phase 2 (6): `--shallow`, `--si`, `--sort=name`, `--sort=count`, `--reverse`, `--sort=name --reverse`.
   - Phase 3 (3): `--bars`, `--tree --depth=3`, `--histo=all`.
   - 16 fixtures × 13 combos × 10 reruns = 2,080 invocations producing 1,872 per-(fixture,combo) baseline comparisons.
- [ ] **Cancellation tests** still clean under every new flag: SIGINT mid-walk → exit 2 + `(interrupted)` footer + goleak clean, including `--tree --depth=10` (worker leak surface is unchanged).
- [ ] **Fuzz tests** still clean: `go test -fuzz=FuzzStripVolatile -fuzztime=10s ./internal/render`, `go test -fuzz=FuzzJSONRender -fuzztime=10s ./internal/render` (now exercises histograms path), `go test -fuzz=FuzzFormat -fuzztime=10s ./internal/units` — all run clean.
- [ ] `--version` / `-v` and all Phase 1 + Phase 2 flags still work (regression).
- [ ] CHANGELOG updated; `PHASE_3.md` remains in repo (`git ls-files` shows it).
- [ ] CI workflow green; no new permission-broadening or skipped-test changes.

---

## 7. Out of scope (explicitly)

- Anything listed in § 1 "Out of scope".
- Linux fast path (`internal/walk/linux`) — **Phase 4**.
- io_uring — **Phase 5**.
- `--walker=auto|linux|stdlib` flag (no second implementation to choose from yet) — **Phase 4**.
- Bench harness; throughput comparisons against `du`.
- Hierarchical JSON variant (a `tree` field in JSON output). Schema v2 territory.
- Histogram CSV / TSV. JSON is the structured format.
- Additional histogram types (mtime, owner, permission). Future phases if user demand.
- Color in tree branch glyphs or histogram bars. SIZE column only.
- Snapshot/diff mode, watch mode, interactive TUI — explicit non-goals from SPEC § 2.

---

## 8. Anchor comments

Hot paths in Phase 3 that warrant `AIDEV-NOTE:`:

- `internal/histo/histo.go` — last-8 ASCII truncation rule for ext key (more discriminating than first-8); Phase-3 4-bucket fanout split (consistent with SPEC § 9.3's worked example which shows the `≥100` "trouble spot" bucket); nil-receiver safety on every `Add*` method; lazy-map-init in `Ext.AddFile` so zero-value `&Ext{}` is safe.
- `internal/reduce/reducer.go` — Phase B histogram hook gated on `Leaf.Files > 0` (owners-only by design; matches `Σ size.count == totals.files` in non-shallow mode); under `--shallow` the gate tightens to `s.Leaf.Parent.Depth == 0` so deeply-nested leaves don't contribute (matches shallow totals.Files); `phaseBHistoTree` placement is between `computeAttributedTo` and `dirInodes`/`leafInodes` clear + `pruneLeaves` (so dir owner selection and fanout-pre-prune are both correct); `result.Histo` is the same pointer as `opts.Histo`.
- `internal/model/types.go` — new `DirNode.Depth` field (Phase 3 addition for histogram-pass owner-depth lookup; populated at Phase A creation site).
- `internal/render/tree.go` — operand rows are sized lines per SPEC § 9.2 (NOT unsized `<operand>:` headers); `--depth=0` renders that single operand row only; prefix concatenation in the hot path is allocation-conscious; `stripElapsed` helper centralized for golden tests.
- `internal/render/bars.go` — floor (not round) for the full-cell count; zero-scaleMax fallback.
- `internal/render/histo.go` — top-20 ext truncation is renderer-only (JSON is full); JSON bucket names are ASCII while renderer uses en-dash + `≥` for human display (intentional divergence); 4-bucket fanout split is the Phase 3 contract.
- `cmd/dude/main.go` — `--depth` without `--tree` rejection via `Flags().Changed("depth")` (cobra default 3 must not trip the rejection); `--tree --shallow` is allowed.
- `internal/testfix/fixture.go` — `OracleOpts` is the extension point for non-boolean prediction state (depth, histo subset); `PredictWithHisto` is an independent reimplementation of the reducer's histogram updates (same intentional duplication pattern as Phase 1/2 oracle).

Grep with `grep -rn "AIDEV-" .` before any work in those areas.

---

## 9. Verification commands (final pass)

After Milestone 6, run these in order. All should succeed:

```sh
# Hygiene
make fmt-check
make tidy-check
make vet
make lint

# Build & full test matrix
make build && ls -la ./dude
make test
make race

# Unit-level sanity
./dude --version            # expect: dude 0.0.0-dev
./dude --help               # expect: usage block with all Phase 1+2+3 flags
./dude /tmp                 # expect: real output, --color=auto-detected
./dude --bars /tmp          # expect: BAR column with █/░ glyphs
./dude --tree /tmp          # expect: sized operand row + 3 levels of children
./dude --tree --depth=1 /tmp        # expect: 1 level of children only
./dude --tree --depth=0 /tmp        # expect: one sized row per operand (no children)
./dude --tree --shallow /tmp        # expect: tree rows show own-bytes only
./dude --histo=size /tmp    # expect: size histogram block appended
./dude --histo=ext /tmp     # expect: ext histogram block appended
./dude --histo=tree /tmp    # expect: depth+fanout block appended (4 fanout buckets)
./dude --histo=all /tmp     # expect: all three blocks in order

# JSON
./dude --histo=all --json /tmp | jq '.histograms | keys'    # ["size","ext","tree"]
./dude --histo=all --json /tmp | jq '.histograms.size.buckets[0]'  # {"name":"<1 KiB","count":N,"bytes":B}
./dude --histo=all --json /tmp | jq '.histograms.tree.fanout | keys'  # ["0","1-9","10-99","100+"]
./dude --tree --json /tmp > /tmp/a.json
./dude --json /tmp > /tmp/b.json
diff <(jq 'del(.started_at, .elapsed_ms)' /tmp/a.json) \
     <(jq 'del(.started_at, .elapsed_ms)' /tmp/b.json)
# Expect: no diff (--tree is ignored in JSON).

# Validation
./dude --depth=2 /tmp                  # expect: exit 1, "--depth is only meaningful with --tree"
./dude --tree --depth=-1 /tmp          # expect: exit 1, "--depth must be ≥ 0"
./dude --histo=foo /tmp                # expect: exit 1, "invalid --histo=foo"

# Determinism smoke (full orthogonal matrix — 13 combos).
# Combos: Phase 1 baseline (4) + Phase 2 additions (6) + Phase 3 additions (3).
for combo in '' '--bytes' '--apparent-size' '--bytes --apparent-size' \
             '--shallow' '--si' '--sort=name' '--sort=count' '--reverse' \
             '--sort=name --reverse' \
             '--bars' '--tree --depth=3' '--histo=all'; do
    for i in 1 2 3; do
        # shellcheck disable=SC2086
        ./dude --json $combo /var/log > "/tmp/dude.${combo// /_}.$i.json"
    done
    diff <(jq 'del(.started_at, .elapsed_ms)' "/tmp/dude.${combo// /_}.1.json") \
         <(jq 'del(.started_at, .elapsed_ms)' "/tmp/dude.${combo// /_}.2.json") || { echo "combo=$combo not deterministic"; exit 1; }
    diff <(jq 'del(.started_at, .elapsed_ms)' "/tmp/dude.${combo// /_}.2.json") \
         <(jq 'del(.started_at, .elapsed_ms)' "/tmp/dude.${combo// /_}.3.json") || { echo "combo=$combo not deterministic"; exit 1; }
    # Expect: no diffs for any combo.
done

# Histogram count-conservation (owners-only + shallow-aware by construction)
./dude --histo=size --json /tmp | jq '[.histograms.size.buckets[].count] | add' > /tmp/h.count
./dude --histo=size --json /tmp | jq '.totals.files' > /tmp/t.files
diff /tmp/h.count /tmp/t.files
# Expect: equal under default mode (count-conservation).

./dude --histo=size --shallow --json /tmp | jq '[.histograms.size.buckets[].count] | add' > /tmp/h.count.sh
./dude --histo=size --shallow --json /tmp | jq '.totals.files' > /tmp/t.files.sh
diff /tmp/h.count.sh /tmp/t.files.sh
# Expect: equal under --shallow (shallow gate restricts histogram to operand-root direct leaves).

# Note: no general byte-conservation is promised — histograms describe
# the file distribution, not a partition of totals.bytes.

# Tree golden tests (with elapsed-strip)
go test ./cmd/dude -run TestE2E_TreeGolden -v
# Expect: all golden files match after stripElapsed normalization.

# Histogram round-trip (oracle vs reducer)
go test ./cmd/dude -run TestE2E_HistoRoundTrip -v
# Expect: every (fixture × enabled-histo-subset) round-trips.

# Cancellation under --tree
( ./dude --tree /home & PID=$!; sleep 0.2; kill -INT $PID; wait $PID; echo "exit=$?" ) | grep -q "exit=2"
# Expect: exit code 2 on SIGINT mid-walk under --tree.

# Fuzzing (timeboxed)
go test -fuzz=FuzzJSONRender -fuzztime=10s ./internal/render
go test -fuzz=FuzzStripVolatile -fuzztime=10s ./internal/render
go test -fuzz=FuzzFormat -fuzztime=10s ./internal/units
# Expect: no crashes, no diff failures.

# CI (push the branch)
git push origin <branch>
# Then verify the GitHub Actions run is all green.
```

If all of the above passes, Phase 3 is done. Proceed to drafting PHASE_4.md (Linux fast path: `internal/walk/linux` with `getdents64` + `statx`).
