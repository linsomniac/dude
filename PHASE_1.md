# Phase 1 — MVP walker, two-phase reducer, exact-testable output

> **Purpose:** add the first functional behavior — a parallel `stdlib` walker that produces correct, deterministic, `du`-equivalent disk-usage output for non-overlapping fixtures and matches a precomputed oracle for hardlinks and overlapping operands. Phase 2+ adds `-L`/`-x`/`-l`, progress UI, tree mode, histograms, the Linux fast path, etc.
> **Reference:** [SPEC.md § 13](./SPEC.md) Phase 1 row; the implementation contract is § 6.2 / § 6.3 / § 6.5 / § 6.8 / § 6.9 / § 8 / § 9 / § 10 / § 11.
> **Definition of Done:** see § 6 below.

---

## 1. Scope

In scope (Phase 1 must ship all of these):

- `internal/model` — all wire/state types from SPEC § 8 (`EntryKind`, `Entry`, `DirBatch`, `RootEntry`, `RootSpec`, `DirJob`, `DevIno`, `ErrCounts`, `ReducerInput` interface) plus the cross-package state types from § 6.4 / § 6.5 (`LeafResult`, `DirNode`, `LeafInodeRec`, `DirInodeRec`, `LeafSighting`, `DirSighting`). All exported because `internal/reduce` mutates them and `internal/render` reads them.
- `internal/walk` — `Walker` interface (SPEC § 6.3) and **`internal/walk/stdlib`** — a coordinator-queue-based parallel walker (SPEC § 6.2). Per-job processing handles the `EACCES`/`EPERM`/`ENOENT`/other error matrix from § 6.2 steps 1, 3, 5a/b/c. No `-L`/`-x`/`-l`/`--exclude` yet.
- `internal/reduce` — two-phase reducer (SPEC § 6.5). Phase A streams `DirBatch`/`RootEntry` into `dirNodes`/`dirInodes`/`leafInodes`, wires parent links per § 6.5 step 1. Phase B.1 attributes dir self-bytes; Phase B.2 attributes leaf bytes; both honor the lex-`(path, RootIdx)` argmin with the `--count-links` short-circuit (when `--count-links` is wired in Phase 2; Phase 1 implements the lex path and adds a stub for the `-l` branch). Phase C rolls up `Bytes` *and* `Files`. After Phase B, drop `leafInodes` and prune `DirNode.Leaves` to the render window (§ 6.5 Leaf retention).
- `internal/console` — `ConsoleWriter` with `permOnce`-gated sentinel message (SPEC § 6.9). No progress UI yet (Phase 2). `--verbose` logging path.
- `internal/units` — size formatter for IEC (`KiB`/`MiB`/`GiB`/…) and `--bytes` (raw int64) modes. SI (`KB`/`MB`/…) is Phase 2.
- `internal/render` — `flat` renderer (SPEC § 6.8 / § 9.1) with the deterministic primary-plus-path-plus-RootIdx sort (§ 6.8 ordering table). `json` renderer producing the v1 schema (SPEC § 9.4). `tree`/`histo`/`bars` are Phase 3.
- `internal/testfix` — declarative fixture generator that materializes a tree on disk **and precomputes per-row + total expected bytes in both disk and apparent modes** (SPEC § 11.1). Includes the overlapping-operand and hardlink predictors.
- `cmd/dude` — CLI wiring. Flag set (Phase 1 only, per SPEC § 4 / § 5, with the Phase 1 `-h` deviation in § 4.12 below): `--human` (default; `-h` stays bound to `--help`), `--bytes`, `-n N, --top N`, `--apparent-size`, `--json`, `--workers N`, `--verbose`. `--sort` / `--reverse` are Phase 2 — Phase 1 hardcodes `size` desc. `--version` / `-v` stay from Phase 0.
- Goroutine-leak detection via `go.uber.org/goleak` in cancellation tests.

Out of scope (Phase 2 or later):

- `-L`, `-x`, `-l`, `--exclude`, `--shallow`, `--si`, `--sort`, `--reverse`, `--color`, `--progress`, `--quiet`.
- Progress UI (`schollz/progressbar/v3`).
- Tree output (`--tree`, `--depth`), bars (`--bars`), histograms (`--histo=...`).
- Linux fast path (`internal/walk/linux`).
- io_uring (`internal/walk/uring`).
- Per-component `..` existence verification (documented Phase 1 limitation, SPEC § 6.3 step 1).
- Bench harness.

This file stays in-tree permanently as a historical record of the Phase 1 plan.

---

## 2. Repo bootstrap

`/home/sean/aix/dude` is on `master` with Phase 0 committed as `baaff6a`. Phase 1 work happens on `master` (small commits) or on a feature branch with one squash-merge at the end — operator's call.

Verify before starting:
```sh
cd /home/sean/aix/dude
git status                 # clean working tree
git log --oneline -3       # expect: Phase 0 scaffold + spec history
go build ./...             # should still be green from Phase 0
make test race lint        # all green
```

Phase 1 introduces real code, so each milestone (§ 5) should be one commit and `make build fmt-check tidy-check vet test race lint` must pass at the end of every milestone.

---

## 3. Directory layout (additions)

```
.
├── PHASE_1.md            ← this file (new)
├── cmd/
│   └── dude/
│       ├── doc.go        (Phase 0; unchanged)
│       ├── main.go       (Phase 0 stub; replaced in M9)
│       └── main_test.go  (new — CLI integration tests)
└── internal/
    ├── console/
    │   ├── doc.go        (Phase 0 stub; replaced)
    │   ├── console.go    (new)
    │   └── console_test.go
    ├── model/
    │   ├── doc.go
    │   ├── types.go      (new — all SPEC § 8 + reducer-internal types)
    │   └── types_test.go
    ├── reduce/
    │   ├── doc.go
    │   ├── reducer.go    (new — Phase A / B.1 / B.2 / C)
    │   ├── phase_b_test.go
    │   └── reducer_test.go
    ├── render/
    │   ├── doc.go
    │   ├── flat.go       (new)
    │   ├── flat_test.go
    │   ├── json.go       (new)
    │   ├── json_test.go
    │   └── sort.go       (new — shared comparator, § 6.8 ordering table)
    ├── testfix/
    │   ├── doc.go
    │   ├── fixture.go    (new — Spec → on-disk tree + oracle)
    │   └── fixture_test.go
    ├── units/
    │   ├── doc.go
    │   ├── units.go      (new — IEC + bytes formatter)
    │   └── units_test.go
    └── walk/
        ├── doc.go
        ├── walker.go     (new — Walker interface, WalkOptions, shared helpers)
        └── stdlib/
            ├── doc.go    (new)
            ├── coordinator.go    (new — unbounded job queue, in-flight invariant)
            ├── coordinator_test.go
            ├── walker.go         (new — per-job processing, per-root WalkRoot)
            └── walker_test.go
```

Phase 0's `internal/histo/`, `internal/errs/`, `internal/progress/` stay as `doc.go` stubs. They get content in later phases (histo: Phase 3; progress: Phase 2; errs: Phase 2 or folded into `console` — TBD by Phase 2 plan).

---

## 4. File-by-file

This section gives the **intent and contract** for each Phase 1 file. It doesn't reproduce the full implementation — those are derived from SPEC.md.

### 4.1 `internal/model/types.go`

All types from SPEC § 8 plus § 6.4 / § 6.5. Single file is fine — types are small and tightly coupled. No methods on the types here; behavior lives in `reduce`, `walk/stdlib`, `render`.

Required types (each must match SPEC verbatim — section pointers given):

| Type | SPEC ref |
| --- | --- |
| `EntryKind` (`KindFile`, `KindDir`, `KindSymlink`, `KindSpecial`) | § 8 |
| `Entry` | § 8 (with the multi-line `Bytes` comment from v3.3) |
| `DirBatch` | § 8 (with v3.3 `Errs ErrCounts` + `ErrUnreadable bool`) |
| `RootEntry` | § 8 |
| `RootSpec` | § 6.3 |
| `WalkOptions` | § 6.3 |
| `DirJob` | § 8 |
| `DevIno` | § 8 |
| `ErrCounts` | § 8 (Phase 1 introduces this) |
| `ReducerInput` interface + `isReducerInput()` markers | § 6.3 |
| `LeafResult` | § 6.5 |
| `DirNode` | § 6.5 |
| `DirInodeRec`, `DirSighting`, `LeafInodeRec`, `LeafSighting` (exported because `internal/reduce` consumes them across the package boundary) | § 6.4 |

`AIDEV-NOTE:` on `DirBatch.ErrUnreadable` explaining that it does NOT imply `Entries == nil` (earlier `Continued` batches may have flushed).

### 4.2 `internal/walk/walker.go`

Public surface for `internal/walk`:

```go
package walk

type Walker interface {
    WalkRoot(ctx context.Context, opts model.WalkOptions, root model.RootSpec, sink chan<- model.ReducerInput) error
}
```

Plus any shared helpers needed by `stdlib` and (later) `linux`. Phase 1 only needs the interface.

### 4.3 `internal/walk/stdlib/coordinator.go`

The coordinator-owned unbounded FIFO of `DirJob` values, guarded by `sync.Mutex` + `sync.Cond`, per SPEC § 6.2. Key invariants (verbatim from § 6.2):

- `Push` is non-blocking; `Pop` blocks until a job is available, the queue is closed, or `ctx`/cancellation fires.
- In-flight: `inflight = (#jobs in queue) + (#workers currently processing a job)`. `AddInFlight(n)` is called before `Push`; `Done()` is called after a worker finishes (atomic decrement; if it hits 0 and not cancelled, close the queue).
- Cancellation watcher: spawned in `NewCoordinator(walkCtx)` where `walkCtx` is derived from the caller; `defer walkCancel()` in `WalkRoot` reaps the watcher on clean return (§ 6.2 v3.3 fix).
- `Pop` checks `cancelled` after every `Wait`.

`AIDEV-NOTE:` on the `AddInFlight(n)` → `Push` ordering invariant (§ 6.2 pseudocode: `AddInFlight` must precede `Push`, so the coordinator can never observe `inflight == 0` while a child is still in transit between workers) and on the watcher reap. These are subtle; the tests must catch reorderings.

### 4.4 `internal/walk/stdlib/walker.go`

Implements `walk.Walker` for the stdlib path. Per-job processing follows SPEC § 6.2 steps 1–6 exactly:

- **Step 1 (open):** `os.Open(path)`; classify `EACCES`/`EPERM`/`ENOENT`/other; emit one `DirBatch` with the right `Errs` + `ErrUnreadable` flags (or, for a root job, return the error to the CLI).
- **Step 2/3 (stream + stat):** `f.ReadDir(4096)` in chunks; `os.Lstat` each entry; compute `Entry.Bytes` per § 3.1 (disk vs apparent) including specials → 0 in apparent; classify metadata errors into the running `ErrCounts`.
- **Step 4 (working batch):** appended-to as entries stream in; emit on 4096-cap with `Continued: true`; subdir entries go to `pendingSubdirs`. **After each `Continued: true` emit, reset the running `ErrCounts` to zero** so subsequent batches carry only the errors accumulated in *their* processing window (SPEC § 8 `Errs` comment: "accumulated for this batch's processing window"). Without this reset, a perm error before a split would be double-counted on the final batch.
- **Step 5 (end-of-enumeration):** final batch with `Continued: false`, `SubdirCount: len(pendingSubdirs)`, `Errs`, `ErrUnreadable` per success / 5b / 5c case. The final batch's `Errs` covers only the window since the last `Continued` emit (or since open, if no `Continued` emit happened).
- **Step 6 (push subdirs):** after final batch is delivered, `AddInFlight(1)` + `Push` for each `pendingSubdirs` entry, with `Ancestors = append-copy(parent.Ancestors, parent.(Dev, Ino))`. Phase 1 doesn't actually use `Ancestors` (no `-L`), but the data is plumbed.

**Sink send protocol (cancellation safety, SPEC § 6.2):** every send to `sink` MUST `select` on `ctx.Done()`:

```go
select {
case sink <- batch:
    // delivered
case <-walkCtx.Done():
    return walkCtx.Err()
}
```

Without this, a worker can block forever on a stalled-reducer sink even after the coordinator's watcher has set `cancelled = true`. The coordinator's `Pop` cooperates by returning `false` on cancel; sink sends must cooperate too. The test in `coordinator_test.go` must explicitly cover the "full-sink + ctx-cancel → workers drain in bounded time" case.

The `WalkRoot` entry point:

```go
func (w *Walker) WalkRoot(ctx context.Context, opts model.WalkOptions, root model.RootSpec, sink chan<- model.ReducerInput) error {
    walkCtx, walkCancel := context.WithCancel(ctx)
    defer walkCancel()

    coord := newCoordinator(walkCtx, opts.Workers)
    coord.AddInFlight(1)
    coord.Push(rootJobFromRootSpec(root))

    // Start N workers; wait for all to exit.
    ...

    // If the root job failed at step 1 with a non-EACCES/EPERM/ENOENT (or any
    // root-fatal class), return the error here so the CLI exits 1 per § 3.5.
    if rootErr := coord.RootError(); rootErr != nil {
        return rootErr
    }
    return nil
}
```

`AIDEV-NOTE:`s should mark: the depth-0 abort path in step 1/5b; the emit-before-push ordering; the `walkCancel` defer.

### 4.5 `internal/reduce/reducer.go`

Single goroutine, single owner. Public surface:

```go
type Reducer struct { /* private fields */ }

func New(cw *console.Writer, opts ReducerOptions) *Reducer

type ReducerOptions struct {
    ApparentSize bool      // mirrors WalkOptions.ApparentSize — needed to resolve RootEntry leaf Bytes
                           // from RootSpec (specials → 0 in apparent, regular files → Size, etc.)
    CountLinks   bool      // -l (Phase 2 wires it; Phase 1 hardcodes false)
    RenderDepth  int       // 1 for flat (Phase 1); higher in Phase 3
    Shallow      bool      // (Phase 2)
}

// Run drains the sink, then runs Phases B.1, B.2, C. Returns the per-root
// info list (one entry per CLI operand, in CLI order), aggregated totals,
// and whether the run was interrupted (ctx cancelled mid-walk).
//
// `roots` is the **pre-stat'd, in-CLI-order** descriptor list: the reducer
// uses each entry's `Operand`/`Spec` to seed `Result.Roots[i]` up front, so
// even operands that emit zero batches (cancelled before their walk starts,
// or instantly-disappeared roots) still show up in the result with a
// well-formed `RootInfo`. Without this, `RootInfo.Operand`/`Spec`/`Kind`
// would be inferable only from `DirBatch.DirPath` (no original operand
// string) and unstarted roots would be silently dropped.
func (r *Reducer) Run(ctx context.Context, sink <-chan model.ReducerInput, roots []RootDescriptor) (*Result, error)

type RootDescriptor struct {
    Operand string             // exactly what the user typed, pre-Clean
    Spec    model.RootSpec     // post-stat, populated by the CLI
}

type Result struct {
    Roots       []*RootInfo  // one per CLI operand, in CLI order
    Totals      Totals
    Interrupted bool         // ctx cancelled mid-walk → renderers append "(interrupted)" /
                             // set "interrupted": true; main maps this to exit 2.
}

type RootInfo struct {
    Operand      string             // exactly what the user typed (pre-Clean)
    Spec         model.RootSpec     // post-stat
    Node         *model.DirNode     // the (possibly synthetic) root DirNode produced in Phase A
    AttributedTo int                // -1 if this root's *root inode* owns its bytes after Phase B;
                                    // otherwise the RootIdx of the lex-smaller winner that owns
                                    // the root inode. NOTE: this describes the ROOT INODE ONLY,
                                    // not the whole subtree — descendants under this operand may
                                    // still own *their* bytes via leafInodes attribution. Used by
                                    // the flat renderer to emit "(root inode attributed to operand:
                                    // ...)" and by JSON's `sections[].attributed_to`.
                                    //
                                    // Computation differs by root kind, all done in the Phase B
                                    // post-pass (§ 4.5) while the inode maps are still alive:
                                    //   • Directory root: look up dirInodes[(Spec.Dev, Spec.Ino)];
                                    //     if this root's DirNode lost the Phase B.1 owner pick,
                                    //     AttributedTo = winner.RootIdx; else -1.
                                    //   • Non-directory (file/symlink/special) root: look up
                                    //     leafInodes[(Spec.Dev, Spec.Ino)]; if this root's
                                    //     LeafResult lost the Phase B.2 owner pick,
                                    //     AttributedTo = winner.RootIdx; else -1.
                                    //   • Unstarted root (cancelled before its walk): -1; the
                                    //     Result.Interrupted signal + the placeholder's empty
                                    //     Leaves/Children carry the user-facing message.
}

type Totals struct {
    Bytes              int64
    Files              int64
    Dirs               int64
    PermDenied         int64  // aggregated from ErrCounts across all batches
    NotFound           int64
    OtherErrors        int64
}
```

Internals:

- `dirNodes map[dirKey]*model.DirNode` — keyed by `(RootIdx, DirPath)`.
- `dirInodes map[model.DevIno]*model.DirInodeRec`.
- `leafInodes map[model.DevIno]*model.LeafInodeRec`.
- `rootInfo []*RootInfo` — pre-allocated at `Run` start, length `len(roots)`. **Each entry is seeded immediately from its `RootDescriptor`** with `Operand`, `Spec`, and an empty `Node` (a synthetic placeholder `DirNode{Path: Spec.Path, RootIdx: i, SelfBytes: 0}`). When the root's first `DirBatch` arrives (for dir roots) or its `RootEntry` arrives (for non-dir roots), the placeholder is enriched in place — the `Node` keeps the same pointer, its `SelfBytes` is set, and for non-dir roots its single `LeafResult` is appended to `Node.Leaves`. For roots that never receive an event (`Result.Interrupted == true` and the operand was past the cancellation point), the placeholder remains as-is: the flat renderer (§ 4.7) recognizes a dir-kind placeholder with zero `Children`/`Leaves` as "no rows but section still appears" and a non-dir-kind placeholder with zero `Leaves` as the explicit `(not walked — interrupted)` row.

**Phase A** (per `DirBatch` arrival, exactly as SPEC § 6.5 step 1–4):
1. Look up `dirKey{RootIdx, DirPath}` in `dirNodes`. If absent:
   - Create with `SelfBytes = DirBytes`, `OwnBytes = 0`.
   - If `Depth == 0`, record into `rootsByIdx[RootIdx]`. If `Depth > 0`, find parent by `dirKey{RootIdx, filepath.Dir(DirPath)}` — MUST exist per emit-before-push — and append self to `parent.Children`, set `self.Parent = parent`.
   - Append `dirSighting{Node, RootIdx}` to `dirInodes[(DirDev, DirIno)].Sightings`. Set `SelfBytes` on the rec on first sighting.
2. For each `Entry` in the batch:
   - Construct a `LeafResult{..., Parent: node}` (parent always set — SPEC § 6.5 v3.3 fix).
   - Append to `node.Leaves`.
   - Append `leafSighting{Leaf, RootIdx}` to `leafInodes[(Entry.Dev, Entry.Ino)].Sightings`. Set `Bytes` on first sighting.
3. (Phase 3) histograms.
4. (Phase 2) progress atomics.
5. Aggregate `batch.Errs` (`PermDenied`, `NotFound`, `Other`) into the reducer's running totals — this is the **single source of truth** for the footer/JSON unreadable/disappeared/other-errors counts (SPEC § 6.9 single-source-of-truth note). **Increment the dir count by 1 only on the final batch of each dir** (`Continued: false`), so a 4096-split big dir is still counted as one dir; `SubdirCount` is informational only (Phase 3 fanout histo will use it). Do NOT use `ErrUnreadable` to drive the unreadable count — `ErrCounts.PermDenied` is authoritative.

**Phase A for `RootEntry`** (file/symlink/special root operand):

- Create a synthetic root `DirNode` keyed `(RootIdx, RootSpec.Path)` with `SelfBytes = 0`. Register into `rootsByIdx[RootIdx]`. **Do NOT** register a dir-inode sighting.
- Build the `LeafResult` with `Parent: synthroot`. Resolve `Bytes` from `RootSpec` per `opts.ApparentSize` and § 3.1 (specials → 0 in apparent, regular files → `Size`, symlinks → `Size`).
- Append to `synthroot.Leaves`; append `leafSighting` to `leafInodes`.

**Phase B.1** (after sink closes): iterate `dirInodes`, pick owner by lex-`(Node.Path, RootIdx)` argmin; set `owner.Node.OwnBytes += D.SelfBytes`. With `-l` (Phase 2), every sighting gets `+= D.SelfBytes`.

**Phase B.2** (after B.1): iterate `leafInodes`, pick owner by lex-`(Leaf.FullPath, RootIdx)` argmin; set `owner.Leaf.Bytes = R.Bytes; owner.Leaf.Files = 1; owner.Leaf.Parent.OwnBytes += R.Bytes; owner.Leaf.Parent.OwnFiles += 1`. With `-l`, every sighting fully accounted.

**Phase B post-pass (in order):**

1. **Compute `RootInfo.AttributedTo`** for every root by reading the still-populated maps:
   - For directory roots: look up `dirInodes[(Spec.Dev, Spec.Ino)]`; if this root's `DirNode` is not the lex-min owner, set `AttributedTo = winner.RootIdx`; else `-1`.
   - For non-directory (leaf) roots: look up `leafInodes[(Spec.Dev, Spec.Ino)]`; if this root's `LeafResult` is not the lex-min owner, set `AttributedTo = winner.RootIdx`; else `-1`.
   - For unstarted roots (the reducer seeded a placeholder `RootInfo` but no batch ever arrived; only possible under cancellation): `AttributedTo = -1` — they're shown with no contribution and `Result.Interrupted == true`.
2. Drop the `leafInodes` and `dirInodes` maps — they're no longer needed for any output.
3. Prune each `DirNode.Leaves` to depth ≤ `opts.RenderDepth` (Phase 1 = 1).

**Phase C:** post-order traversal from `rootsByIdx`. `node.Bytes = node.OwnBytes + Σ child.Bytes`; `node.Files = node.OwnFiles + Σ child.Files`. `Shallow` (Phase 2) skips this and renders `OwnBytes`/`OwnFiles`.

**Cancellation behavior:** if the sink closes early (due to caller cancellation via SIGINT or `ctx`), Phase B/C still run on whatever was collected — `Result` is internally consistent (deduped, rolled up). The `Result` carries a `Interrupted bool` field set true if `ctx.Err() != nil` when Phase A exited; the flat renderer appends ` · (interrupted)` to the footer when this is true. **This is Phase 1 territory, not Phase 2** — exit code 2 + interrupted footer are SPEC § 3.5 / § 7 requirements that must work on day 1.

`AIDEV-NOTE:`s on: Phase B/C running on partial state; the leafInodes drop being a real memory release; parent lookup in step 1 relying on emit-before-push.

### 4.6 `internal/render/sort.go`

The shared comparator for SPEC § 6.8's deterministic-ordering table. Exports a function `LessFn(opts SortOpts) func(a, b any) bool` (or similar) that the flat and JSON renderers both call.

`SortOpts.Key` is `"size"` for Phase 1 (the other values land in Phase 2). The comparator extracts the canonical `(path, rootIdx)` pair via:

```go
func canonical(row any) (path string, idx int) {
    switch x := row.(type) {
    case *model.DirNode:    return x.Path, x.RootIdx
    case *model.LeafResult: return x.FullPath, x.Parent.RootIdx
    }
    panic("unknown row type")
}
```

Ascending path; ascending rootIdx; `Bytes` descending under `size` mode. Implement `Files` ordering even though it's only used by `count` in Phase 2 (test coverage).

### 4.7 `internal/render/flat.go`

Iterates `Result.Roots` (each is a `RootInfo`) in CLI order. For each `info`:

- **Non-directory root**:
  - Normal case (`info.Spec.Kind != KindDir` and `len(Node.Leaves) == 1` and `len(Node.Children) == 0`): render a single row using that leaf; no section header. (Matches SPEC § 6.8.)
  - Cancelled-before-dispatch (`info.Spec.Kind != KindDir` and `len(Node.Leaves) == 0`; possible when `Result.Interrupted == true` and the operand never had its `RootEntry` sent): render a single row showing the path with `0` bytes and a trailing `  (not walked — interrupted)` note. Same shape as the normal case, just signaled to the user.
- **Directory root, single-operand run** (only one operand on the command line): render direct children (`Node.Children` + `Node.Leaves`) sorted with `sort.LessFn`, apply `--top N`, no section header (matches SPEC § 9.1).
- **Directory root, multi-operand run**: each operand gets a section header (`<info.Operand>:` on its own line, blank line above for separation), followed by sorted direct children with `--top N` applied, followed by a blank line.
- **Operand whose root inode is attributed elsewhere** (`info.AttributedTo != -1`): the section appears with its header and any child rows, **and** a final line `  (root inode attributed to operand: <Result.Roots[info.AttributedTo].Operand>)`. The decision is the explicit `info.AttributedTo` field set in the Phase B post-pass (§ 4.5) — **never** inferred from "all child rows are 0", which would mis-trigger on legitimate zero-byte content (apparent-size empty dirs, zero-byte files). The winner is the operand with the lex-smaller `(path, RootIdx)`; that's not always the *earlier* one — `dude /z /a` resolves to `/a` even though `/a` came second. Note that `AttributedTo != -1` describes only the root inode itself — descendants under this operand may still own *their* bytes (e.g., overlapping operands `/r /r/sub` with an in-`/r/sub` hardlink owned by an unrelated `/a` root operand: `/r/sub`'s root inode is attributed to `/r`, but the hardlink's bytes live under `/a`, not under either of these two). The flat renderer therefore says "root inode attributed", not "fully attributed", so the reader knows to read the per-row bytes for the rest. Single-operand runs always have `AttributedTo == -1`.

Then the footer: totals (Bytes / Files / Dirs / PermDenied / NotFound / OtherErrors) plus elapsed-time. If `result.Interrupted`, append `· (interrupted)` to the footer. Specifics:

```
SIZE      PATH
N         /path/to/big/dir
M         /path/to/file
───────────────────────────
N+M total · X files · Y dirs · K unreadable · Z disappeared · W other errors · T s
```

Apply units formatting via `internal/units`. `--bytes` mode prints raw `int64`; otherwise IEC.

### 4.8 `internal/render/json.go`

SPEC § 9.4 schema v1, emitted via `json.Encoder` with `SetEscapeHTML(false)` and a stable key order (use a struct, not a map, so Go's encoder writes keys in declaration order). Phase 1 introduces a `sections` array — one element per operand — alongside the flat `entries` array. `sections` is what tests assert overlap behavior against; `entries` exists for downstream consumers that just want a flat row list.

```go
type jsonOutput struct {
    Schema      int             `json:"schema"`
    Roots       []string        `json:"roots"`
    StartedAt   time.Time       `json:"started_at"`
    ElapsedMs   int64           `json:"elapsed_ms"`
    Interrupted bool            `json:"interrupted"`  // SPEC § 3.5 — true when ctx cancelled
    Totals      jsonTotals      `json:"totals"`
    Sections    []jsonSection   `json:"sections"`     // one per operand, CLI order
    Entries     []jsonEntry     `json:"entries"`      // flat (sections concatenated) for convenience
    // Histograms field intentionally omitted in Phase 1 (Phase 3).
}
type jsonTotals struct {
    Bytes              int64 `json:"bytes"`
    Files              int64 `json:"files"`
    Dirs               int64 `json:"dirs"`
    SkippedUnreadable  int64 `json:"skipped_unreadable"`
    OtherErrors        int64 `json:"other_errors"`
    // disappeared/NotFound is internal; surfaced via --verbose only in Phase 1.
}
type jsonSection struct {
    Operand       string      `json:"operand"`        // pre-Clean string from the user
    Path          string      `json:"path"`           // post-normalize absolute path
    Kind          string      `json:"kind"`           // "dir" | "file" | "symlink" | "special"
    Bytes         int64       `json:"bytes"`          // rolled-up Bytes for the root DirNode
    Files         int64       `json:"files"`          // rolled-up Files for the root DirNode
    OwnBytes      int64       `json:"own_bytes"`      // root's OwnBytes after Phase B
    AttributedTo  *string     `json:"attributed_to,omitempty"`  // operand of winner when AttributedTo != -1
    Entries       []jsonEntry `json:"entries"`        // direct-child rows under this section
}
type jsonEntry struct {
    Path     string `json:"path"`
    Kind     string `json:"kind"`      // "dir" | "file" | "symlink" | "special"
    Bytes    int64  `json:"bytes"`
    Files    int64  `json:"files"`
    OwnBytes int64  `json:"own_bytes"`
}
```

Ordering: `sections` follow CLI order; within each section, `entries` is sorted with `sort.LessFn` and truncated by `--top N`. The top-level `entries` is the concatenation of each section's `entries` in section order (preserves the flat ↔ text agreement from SPEC § 6.8). `interrupted` always emits (even as `false`) so consumers don't have to handle a missing key.

**Timing values** (`started_at`, `elapsed_ms`) are not in `Result` — the reducer is timing-agnostic. The CLI captures `start := time.Now()` *before* the first walker call and passes `start` to the renderer:

```go
func JSON(w io.Writer, result *Result, roots []string, startedAt time.Time) error
func Flat(w io.Writer, result *Result, startedAt time.Time) error
```

The renderer derives `elapsed_ms = time.Since(startedAt).Milliseconds()` and writes `started_at` as RFC 3339. Both fields are stripped by `StripVolatile` for the determinism oracle.

**Stable-subset comparison helper** for tests:

```go
// StripVolatile parses a Phase 1 JSON document, deletes `started_at` and
// `elapsed_ms`, and re-encodes deterministically. Used by the 10×-rerun
// bit-identity oracle (SPEC § 9.4 stable subset).
func StripVolatile(raw []byte) ([]byte, error)
```

This lives in `internal/render/json.go` because that's where the schema is owned, but it's exported for test use.

### 4.9 `internal/units/units.go`

```go
// Format formats n as an IEC-prefixed string with one decimal place (e.g.,
// "12.3 GiB"). Width is the minimum column width.
func Format(n int64, width int) string

// Bytes formats n as a raw decimal int64 with width-padded right alignment.
func Bytes(n int64, width int) string
```

IEC ladder: `B, KiB, MiB, GiB, TiB, PiB, EiB`. Bytes mode: `strconv.FormatInt(n, 10)`. SI is Phase 2. Negative widths mean no padding.

Edge cases to test: `0` formats as `"0 B"`; `1023` formats as `"1023 B"`; `1024` formats as `"1.0 KiB"`.

### 4.10 `internal/console/console.go`

```go
type Writer struct {
    mu       sync.Mutex
    out, err io.Writer
    isTTY    bool
    permOnce sync.Once
    verbose  bool
}

func New(out, err io.Writer, isTTY, verbose bool) *Writer

func (c *Writer) Out() io.Writer                         // mu-guarded passthrough for renderers
func (c *Writer) Errf(format string, args ...any)        // for normal stderr lines
func (c *Writer) ReportPerm(path string)                 // sentinel-gated (§ 6.9 v3.3)
func (c *Writer) ReportVerbose(format string, args ...any)  // only if verbose
```

No `permSkipped` counter — the reducer's `Totals.PermDenied` is the source of truth (§ 6.9 single-source-of-truth note). `SetProgress` is Phase 2; Phase 1 has no progress UI.

### 4.11 `internal/testfix/fixture.go`

Fixture generator: take a declarative spec, materialize it on disk, precompute oracle.

```go
type Spec struct {
    Name  string       // human label, for error messages
    Files []FileSpec
    Dirs  []DirSpec
    Links []LinkSpec   // symlinks
    Hard  []HardSpec   // hardlinks (multiple paths → one inode)
    Specials []SpecialSpec  // FIFOs only in Phase 1
}

type FileSpec struct {
    Path  string  // relative to fixture root
    Bytes []byte  // file contents (for st_size); test fixtures are small
}

// ... DirSpec, LinkSpec, HardSpec, SpecialSpec analogously ...

// Build creates the fixture in a fresh temp dir; returns the absolute root
// and the precomputed oracle. Caller is responsible for t.Cleanup'ing.
func (s *Spec) Build(t *testing.T) (rootDir string, oracle *Oracle)

type Oracle struct {
    // Cached lookups: each entry has a "scenario key" string (operands joined
    // by NUL plus a mode tag) so the map key is `string`, not a slice.
    cache map[string]*ExpectedScenario
}

// Predict computes (or returns cached) the expected per-row and total bytes
// for `dude <operands>` in the given mode. Implements SPEC § 6.5 Phase B by
// hand (independent of the reducer) — deliberate dup so the two diverge
// noisily if either is wrong.
func (o *Oracle) Predict(operands []string, mode Mode) *ExpectedScenario

type ExpectedScenario struct {
    Sections []ExpectedSection  // one per operand, in CLI order
    Totals   ExpectedTotals
}

type ExpectedSection struct {
    Operand      string         // raw operand string (= RootInfo.Operand)
    Path         string         // post-normalize absolute path
    Kind         string         // "dir" | "file" | "symlink" | "special"
    Bytes        int64          // rolled-up
    Files        int64          // rolled-up
    OwnBytes     int64
    AttributedTo string         // operand of winner, or "" when this root owns its bytes
    Rows         []ExpectedRow  // direct-child rows under this section, in dude's sort order
}

type ExpectedTotals struct {
    Bytes              int64
    Files              int64
    Dirs               int64
    SkippedUnreadable  int64
    OtherErrors        int64
}

type ExpectedRow struct {
    Path     string
    Kind     string  // "dir" / "file" / "symlink" / "special"
    Bytes    int64
    Files    int64
    OwnBytes int64
}
```

The Oracle's predictor implements SPEC § 6.5 Phase B by hand for the test scenario: lex-smallest `(path, RootIdx)` for both leaves and dirs; aggregates rollup per § 6.5 Phase C. This is the test oracle for overlapping operands and hardlink fixtures, where `du` does not promise the same attribution (§ 11.2 oracle table).

`AIDEV-NOTE:` on `Oracle.Predict` explaining the lex-attribution algorithm is duplicated here (intentionally) to catch any reducer mistake — the two implementations are independent.

Standard fixtures (each gets a constructor `func NewFixtureX() *Spec`):

- `NewSmallFlatTree` — 5 files in one dir, no hardlinks, no symlinks, no overlaps.
- `NewSparseAndZeroByte` — one zero-byte file + one sparse file (created via `os.Truncate` after a small write so `st_size` ≫ `st_blocks*512`). Exercises § 3.1 disk-vs-apparent divergence for regular files.
- `NewHardlinkAcrossDirs` — 2 hardlinks at `/r/a/f` and `/r/b/f` to the same inode, plus an unrelated file (matches SPEC § 6.5 Worked Example 1).
- `NewHardlinkAcrossRoots` — file appearing under two CLI roots via hardlink (one inode, two operand-rooted paths). Exercises `leafInodes` dedup *across* `WalkRoot` calls (SPEC § 3.3 "the global dedup maps carry between them").
- `NewOverlappingFileOperand` — directory `.` containing `SPEC.md`; operands `[. SPEC.md]` (matches Worked Example 2).
- `NewOverlappingDirOperands` — directory `/r` containing `/r/sub`; operands `[/r /r/sub]` (matches Worked Example 3).
- `NewUnreadableSubdir` — a directory with `chmod 0` set; expect `ErrUnreadable` + `PermDenied=1` row with self-bytes.
- `NewSymlinkAsOperand` — symlink as a root operand (no -L); expect symlink-as-leaf-root.
- `NewSymlinkToDirTrailingSlash` — symlink to a directory; operand passed with trailing `/`. Per SPEC § 6.3 step 2, the trailing slash causes a second `Stat` that follows the symlink and walks the target as a directory. Confirms POSIX `RequireDir` handling end-to-end.
- `NewInTreeSymlinkNoFollow` — symlink to a regular file *inside* the walked tree; without `-L`, the symlink itself is accounted (size = target-path length under apparent, link-inode blocks under disk) and the target isn't double-counted just because it sits alongside.
- `NewBrokenSymlinkInTree` — symlink to a non-existent path *inside* the walked tree; without `-L`, the symlink is fine (we never tried to stat the target). Confirms § 3.6 "broken symlinks are fine (we never tried to stat the target)".
- `NewFifoSpecial` — a FIFO created at test setup (skip on platforms without `mkfifo`). Exercises § 3.1: `Bytes = st_blocks*512` in disk, `0` in apparent.
- `NewFileAsOperand` — file as a root operand; expect single-row section.
- `NewEmptyTree` — single empty root dir; expect a section with no children.
- `NewExact4096Dir` — a directory with exactly 4096 files (exercises the split-batch boundary: one `Continued:true` batch + one `Continued:false` empty-tail batch).
- `NewBigDirSplit` — a directory with ~9000 entries (exercises ≥ 2 mid-stream splits).

Each fixture's constructor returns a `Spec` whose `Build` materializes the tree and pre-computes the oracle. Fixtures that need elevated permissions to fail (`chmod 0` under root) `t.Skip()` instead of asserting on `EACCES`.

**Fault-injection for error-path tests.** The Phase 1 walker uses the real `os.Open`/`os.ReadDir`/`os.Lstat` directly, so naturally-occurring mid-readdir `EACCES` is hard to engineer through the filesystem (and may not be reproducible when tests run as root, e.g. in some CI configurations). The plan therefore takes a two-layer approach:

1. **End-to-end (FS-real) tests** cover the cases that *do* reproduce reliably on real filesystems: open-time `EACCES` (`chmod 0` on a sub-directory, unprivileged user — `t.Skip()` if `os.Geteuid() == 0`) and the success path. Open-time `ENOENT` mid-walk requires a deletion race that we cannot make deterministic via real syscalls, so the FS-real layer does NOT attempt to test it — it's covered exclusively by injected-error tests below.

2. **Unit-level error-classification tests** target the walker's per-job step 1/3/5 logic directly: a tiny test-only `dirSource` interface (defined inside `internal/walk/stdlib`) lets a fake driver inject open/readdir/lstat errors at deterministic offsets. Used to cover step 5b mid-readdir `EACCES`, step 5c ENOENT, step 5c other-I/O-errors, step 3 per-entry stat error classification (EACCES vs ENOENT vs other), and the `ErrCounts`-reset-between-Continued-batches invariant. The real walker constructs a `dirSource` that wraps `*os.File` for production; tests substitute a fake.

### 4.12 `cmd/dude/main.go`

Replaces the Phase 0 stub. Wires:

1. Parse flags. Validate `--workers >= 1`. Default workers = `runtime.NumCPU()`. If `len(args) == 0`, set `args = []string{"."}` (per SPEC § 5 default-operand contract).
2. Set up a `context.Context` rooted at `signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)` so SIGINT/SIGTERM cancel cleanly. `defer stop()` to release the signal handler.
3. Normalize each operand (capture `RequireDir`; `filepath.Abs`; `filepath.Clean`); enforce POSIX-directory-required check (SPEC § 6.3 step 2). On error, print and exit 1.
4. Pre-stat each operand into a `RootSpec` (SPEC § 6.3 step 2). On error, print and exit 1.
5. Build `ConsoleWriter`, `Reducer`, `WalkOptions`. Capture `startedAt := time.Now()` here — this is the value passed to the renderer's `started_at` / `elapsed_ms` fields.
6. Open the sink channel (`chan ReducerInput`, buffer 1024).
7. Start the reducer goroutine; pass it the sink and the pre-stat'd `[]RootDescriptor` (so the reducer can seed `Result.Roots[i]` for every operand even if some never get walked).
8. For each operand in CLI order:
   - If `ctx.Err() != nil` (SIGINT received): break out of the loop (do not start more roots).
   - If `Kind == KindDir`: invoke `walker.WalkRoot(ctx, opts, root, sink)`. On root-unreadable error (per § 6.2 step 1/5b root-abort), print and exit 1.
   - Else: send a `RootEntry{root}` to the sink (use `select` on `ctx.Done()` so a backpressured-sink + SIGINT doesn't hang).
9. After the last operand (or cancellation), close the sink.
10. Wait for the reducer to return its `Result`.
11. Render: if `--json`, call `render.JSON(console.Out(), result, normalizedOperands, startedAt)`; else `render.Flat(console.Out(), result, startedAt)`. Both renderers honor `result.Interrupted` (flat appends `· (interrupted)`; JSON adds `"interrupted": true`). Both compute `elapsed_ms` from `time.Since(startedAt)`.
12. Exit code per SPEC § 3.5:
    - **0** — success, including when permission skips happened.
    - **1** — root failure / invalid args (already exited via the earlier `os.Exit(1)` paths).
    - **2** — `ctx.Err() == context.Canceled` (SIGINT/SIGTERM) — checked AFTER rendering so the partial output is still flushed.
    - **3** — `os.Stdout.Write` returned an error that is not `EPIPE`. The renderer returns the error up to `main`, which classifies it. `EPIPE` returns 0 (matches `du`).

Flag list (Phase 1 only):

| Flag | Short | SPEC | Behavior |
| --- | --- | --- | --- |
| `--bytes` | — | § 5 | Raw int64 display. |
| `--human` | (none in Phase 1; see note) | § 5 | IEC display (default). |
| `--top N` | `-n N` | § 5 | Truncate to top N rows per section. |
| `--apparent-size` | — | § 5 | Sum `st_size`; specials/dirs → 0. |
| `--json` | — | § 5 | JSON schema v1. |
| `--workers N` | — | § 5 | Default `runtime.NumCPU()`. |
| `--verbose` | — | § 5 (long-only — SPEC v3.2.1) | Per-error log. |
| `--version` | `-v` | § 5 | Phase 0; unchanged. |
| `--help` | (none — see note) | Cobra default | Usage. |

**Shorthand conflicts and Phase 1 deviations:**

- **`-h`.** SPEC § 5 lists `-h` as the shorthand for `--human`, but Cobra auto-binds `-h` to `--help`. Phase 1 resolves this by leaving Cobra's `-h → --help` binding in place and **giving `--human` no shorthand** in Phase 1. Rationale: `--human` is the default mode (users almost never need to ask for it explicitly), `--help` is a much more common immediate need, and reversing Cobra's wiring is non-trivial. SPEC § 5 is the source of truth long-term — Phase 2's plan can revisit if user feedback says `-h ↦ --human` matters.
- **`-v`.** Stays on `--version` (Phase 0 decision, SPEC v3.2.1 changelog).
- **No-operand default.** `dude` with no path argument defaults to `.` (matches `du`'s POSIX-required default operand).

`AIDEV-NOTE:` on the `-h` deviation and the no-operand default. Tests: one CLI test asserts `dude -h` prints usage; another asserts `dude` (with no args) walks `.` and produces a section for it.

### 4.13 Tests

Each package gets `_test.go` files. Key cross-cutting tests:

- **`internal/walk/stdlib/coordinator_test.go`** — randomized push/pop schedules; assert no deadlock, in-flight invariant holds, queue closes on quiescence. `goleak.VerifyNone(t)` at end. Cancellation tests: SIGINT mid-walk, verify clean shutdown.
- **`internal/walk/stdlib/walker_test.go`** — golden DirBatch sequences for the small fixtures.
- **`internal/reduce/phase_b_test.go`** — `Oracle.Predict` round-trip: feed Phase A from a fixture, expect Phase B/C output to match the oracle byte-for-byte. Runs every fixture.
- **`internal/render/flat_test.go`** / **`json_test.go`** — golden output; the JSON test uses `StripVolatile` and asserts 10× re-run bit-identity.
- **`internal/testfix/fixture_test.go`** — sanity: a fixture's reported `Bytes` for files matches actual `os.Stat` on disk.
- **`cmd/dude/main_test.go`** — `os/exec`-based subprocess tests: run `./dude --json ...` against each fixture; compare to oracle. Includes `du`-parity tests for non-overlapping fixtures (skipped if `du` is not on PATH or not GNU 9.x).

---

## 5. Tasks (ordered into buildable milestones)

Each milestone is one commit; the repo must build and pass `make build fmt-check tidy-check vet test race lint` at the end of each. Test counts grow per milestone but the gate stays green.

### Milestone 1 — model types

- Implement `internal/model/types.go` (every SPEC § 8 + § 6.4/§ 6.5 type, no methods).
- Add small unit tests in `internal/model/types_test.go` (`ReducerInput` interface satisfaction; `ErrCounts` zero-value semantics).

Verify: `make build test`. No behavioral changes yet.

### Milestone 2 — coordinator queue

- Implement `internal/walk/stdlib/coordinator.go` (FIFO with cancel watcher; emit-before-push helpers).
- Implement `internal/walk/stdlib/coordinator_test.go` (randomized schedules, deadlock prevention, in-flight invariant, watcher reap on clean return + cancel).

Verify: `make race`. Race detector must be clean. Include a `goleak` assertion in tests.

### Milestone 3 — stdlib walker (single-root)

- Implement `internal/walk/walker.go` (the `Walker` interface).
- Implement `internal/walk/stdlib/walker.go` (per-job processing for one root; no `-L`/`-x`/`-l`).
- Implement `internal/walk/stdlib/fsiface.go` — the small `dirSource` test seam (`OpenDir`, `ReadDir(n)`, `Lstat`). Production uses `osDirSource{}` wrapping `*os.File`; tests substitute a fake.
- Implement `internal/walk/stdlib/walker_test.go` covering:
  - **FS-real path (skip when `os.Geteuid() == 0`):** ordinary tree, empty tree, exact-4096 dir (split batch), `chmod 0` subdir → step-1 `EACCES`, root open failure (non-existent path) → returned error.
  - **Injected-error path (deterministic):** step-1 `EACCES` / `ENOENT` / other-I/O for non-root *and* root jobs; step-3 per-entry metadata errors (each class); step-4 / step-5 sequencing — `ErrCounts` carries on the *next* batch and is reset after each `Continued: true` emit (asserted via injected error before the 4096 boundary plus a no-error tail); step-5b mid-readdir `EACCES` (non-root partial-row, root abort); step-5c mid-readdir `ENOENT` / `Other`.

Verify: `make test race`.

### Milestone 4 — reducer (Phase A + Phase B + Phase C)

- Implement `internal/reduce/reducer.go` (single goroutine, both inode maps, two-phase model, parent/child wiring, rollup of `Bytes` + `Files`).
- Implement `internal/reduce/reducer_test.go` covering: hardlink lex-attribution (Worked Example 1); overlapping file operand (Worked Example 2); overlapping dir operands (Worked Example 3); empty dir creates DirNode; cancellation mid-walk produces a valid Result.

Verify: `make test`.

### Milestone 5 — render: flat + JSON + sort + units

- Implement `internal/units/units.go` and `units_test.go`.
- Implement `internal/render/sort.go` and `sort_test.go` (the § 6.8 ordering table, all three modes for unit coverage even though Phase 1 uses only `size`).
- Implement `internal/render/flat.go` and `flat_test.go` (one fixture covered, golden output).
- Implement `internal/render/json.go` and `json_test.go` (schema v1 + `StripVolatile` + 10×-rerun helper).

Verify: `make test`.

### Milestone 6 — console & testfix

- Implement `internal/console/console.go` and `console_test.go`.
- Implement `internal/testfix/fixture.go` and `fixture_test.go` (`Oracle.Predict`; the standard fixtures listed in § 4.11).

Verify: `make test`. testfix's predict-vs-stat sanity test must pass.

### Milestone 7 — CLI wiring

- Replace `cmd/dude/main.go` with the wiring described in § 4.12. Drop the Phase 0 "not implemented yet" stub.
- Add `cmd/dude/main_test.go` covering: each Phase 1 flag is parsed; bad combinations (e.g. `--bytes --apparent-size` — both allowed, since `--bytes` is display-only and `--apparent-size` is accounting; check spec §4); operand normalization (`/.`, `/..`, trailing `/`); root failure exits 1.

Verify: `./dude --version` (still works); `./dude /tmp` (now produces real output); `make test race lint`.

### Milestone 8 — end-to-end fixture tests

- Add `cmd/dude/e2e_test.go`: for each `testfix` fixture, run `./dude --json ...` and assert against `Oracle.Predict`. For non-overlapping fixtures, also run `du -B1 -s` / `du -b -s` (operand-summary mode — `-s` is required so descendant rows aren't double-counted into the sum) and assert sums match (with a `t.Skip` if `du` is not GNU 9.x or absent).
- Add the 10×-rerun bit-identity test: run the same fixture+flags 10 times via subprocess, `StripVolatile` each output, assert all 10 are byte-equal.
- Add a SIGINT cancellation test: spawn dude against a large fixture, kill mid-walk, verify exit 2 and `goleak` clean.

Verify: `make test race` — all green. Manual smoke: `./dude /var/log` looks reasonable; numbers close to `du`.

### Milestone 9 — Phase 1 polish & DoD pass

- Update `CHANGELOG.md` from "Phase 0 in progress" to "Phase 0 (released) / Phase 1 (in progress)" and list every Phase 1 user-facing addition.
- Run every DoD item in § 6 manually.
- Push, verify CI green.

---

## 6. Definition of Done

Each item must hold:

- [ ] `make build` produces `./dude`.
- [ ] `make fmt-check tidy-check vet test race lint` all pass.
- [ ] Every fixture in `internal/testfix` passes `Oracle.Predict` round-trip in **both** disk and apparent modes.
- [ ] On every **non-overlapping** fixture, `dude --json --bytes <operands>` `totals.bytes` equals `du -B1 -s <operands>` summed across operand-summary lines; `dude --json --bytes --apparent-size` equals `du -b -s` summed. (`-s` produces one line per operand, the right granularity for grand-total comparison — without `-s`, descendant rows are double-counted into the sum. Skipped where `du` is not GNU 9.x.)
- [ ] On every **overlapping** fixture (file-overlap, dir-overlap), `dude --json --bytes` and `dude --json --bytes --apparent-size` per-row + per-section bytes match `Oracle.Predict`.
- [ ] Per-row equality with `du` holds on hardlink-free, non-overlapping fixtures (both disk and apparent).
- [ ] **10× rerun stable-subset bit-identity** (`StripVolatile`) for every fixture under every flag combination Phase 1 supports.
- [ ] **Cancellation tests** are clean: SIGINT mid-walk → exit 2, partial JSON is internally consistent (deduped, rolled up); `goleak.VerifyNone(t)` passes after every test in `walk/stdlib` and `reduce`.
- [ ] `--version` / `-v` still work (Phase 0 regression check).
- [ ] `--verbose` causes per-entry errors to be logged (test on the unreadable-subdir fixture).
- [ ] `--top N` truncates each section's rows but does NOT change `totals` (verify on a fixture with > N children).
- [ ] `--bytes` and `--apparent-size` are display-vs-accounting orthogonal (SPEC § 4 note); both can be passed together.
- [ ] Permission sentinel: first encountered `EACCES` mid-walk prints exactly one message; subsequent ones do not; the count appears in the footer.
- [ ] Operand normalization: `dude /tmp/`, `dude /tmp/.`, `dude /tmp/..` are accepted (or rejected with ENOTDIR for non-directories). `dude file/` errors with ENOTDIR.
- [ ] Exit codes per SPEC § 3.5 — each tested explicitly:
  - **0** — success path: `./dude /tmp` (also: `EPIPE` from piping into `head -1` exits 0, matching `du`).
  - **1** — root failure: `./dude /nonexistent/path` exits 1; `./dude file/` (trailing slash on a non-dir) exits 1 with `ENOTDIR`; invalid flag (`./dude --no-such-flag`) exits 1.
  - **2** — SIGINT: spawn `./dude` against a large fixture, send `SIGINT`, expect exit 2 + a `(interrupted)` footer in flat output (or `"interrupted": true` in JSON).
  - **3** — non-`EPIPE` write error: the renderer is called with a faulty `io.Writer` that returns an arbitrary `*os.PathError` (not `syscall.EPIPE`); main maps the renderer's error to exit 3. Tested directly in `cmd/dude/main_test.go` via dependency injection (the renderer's `io.Writer` is overridable).
- [ ] PHASE_1.md stays in the repo as a historical record (`git ls-files` shows it).
- [ ] CI workflow remains green; no new permission-broadening or skipped-test changes.

---

## 7. Out of scope (explicitly)

- Anything listed in § 1 "Out of scope".
- Tree mode (`--tree`, `--depth N`), bars, histograms — Phase 3.
- Linux fast path — Phase 4.
- io_uring — Phase 5.
- Multi-line progress UI, color output — Phase 2.
- Per-component `..` existence verification (SPEC § 6.3 Phase 1 deviation).
- Network filesystem stalls beyond "workers in-syscall don't crash" — documented in SPEC § 10.

---

## 8. Anchor comments

Hot paths in Phase 1 that warrant `AIDEV-NOTE:`:

- `internal/walk/stdlib/coordinator.go` — emit-before-push invariant; `AddInFlight` ordering; the `walkCtx` reap.
- `internal/walk/stdlib/walker.go` — root vs non-root error classification (§ 6.2 step 1); `ErrCounts` accumulation; the trailing-slash / `RequireDir` POSIX rule.
- `internal/reduce/reducer.go` — Phase B.1 / B.2 lex-`argmin`; parent wiring in Phase A step 1; the leafInodes drop after Phase B.
- `internal/testfix/fixture.go` — the duplicate `Oracle.Predict` is intentional (independent reimplementation).
- `cmd/dude/main.go` — exit-code matrix; `--bytes` vs `--apparent-size` orthogonality.

Grep with `grep -rn "AIDEV-" .` before any work in those areas.

---

## 9. Verification commands (final pass)

After Milestone 9, run these in order. All should succeed:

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
./dude --help               # expect: usage block; flags from § 4.12
./dude /tmp                 # expect: real output, not "not implemented yet"
./dude --json /tmp | jq .schema    # expect: 1
./dude --bytes --apparent-size /tmp | head -5

# Determinism smoke
for i in 1 2 3; do ./dude --json /var/log > /tmp/dude.$i.json; done
diff <(jq 'del(.started_at, .elapsed_ms)' /tmp/dude.1.json) <(jq 'del(.started_at, .elapsed_ms)' /tmp/dude.2.json)
diff <(jq 'del(.started_at, .elapsed_ms)' /tmp/dude.2.json) <(jq 'del(.started_at, .elapsed_ms)' /tmp/dude.3.json)
# Expect: no diffs.

# du parity (non-overlapping). Use -s for operand summaries (not all subdirs).
du -B1 -s /tmp/duovertest | awk '{s+=$1} END {print s}'
./dude --json --bytes /tmp/duovertest | jq .totals.bytes
# Expect: equal.

# CI (push the branch)
git push origin <branch>
# Then verify the GitHub Actions run is all green.
```

If all of the above passes, Phase 1 is done. Proceed to drafting PHASE_2.md.
