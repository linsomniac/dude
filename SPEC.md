# dude — Fast Parallel Disk Usage in Go

> **Status:** Design v3.2 (Phase 0 not yet started)
> **Module:** `github.com/jafo/dude`
> **Binary:** `dude`
> **License:** Creative Commons CC0 1.0
> **Target OS:** Linux (primary), macOS / Windows (best-effort via stdlib fallback)
> **Go version:** ≥ 1.26 (per Go's support window as of 2026-05-26; older `go.mod` may install via `toolchain` directive)

## 1. Overview

`dude` is a multithreaded replacement for `du` aimed at:

- being **dramatically faster** than `du` on big, deep trees (tracked goal: 3–8× on warm cache, 1.5–3× on cold cache; see § 12),
- producing **scannable, human-friendly output** out of the box (sorted by size, human-readable units, optional top-N),
- exposing **light analytics** (size-bucket histogram, per-extension breakdown, depth/fanout histogram, inline size bars),
- failing **gracefully on permission errors** with one clear message instead of a wall of `Permission denied` lines.

The CLI vocabulary stays close to `du` (`-h`, `-x`, `-L`, `-l`, `--apparent-size`) and the size accounting matches GNU coreutils `du` 9.x **for grand totals** under the contract in § 3. Per-row equality with `du` is offered as a goal only for fixtures without hardlinks (§ 11).

## 2. Goals & Non-Goals

### Goals
- Parallel filesystem walk that saturates either CPU or disk, whichever is the bottleneck.
- Useful default output (sorted, human sizes, polite error handling).
- A small set of high-leverage extras: progress UI, top-N, shallow mode, histograms, tree mode.
- A clean internal API so the portable `os.ReadDir` walker and a Linux-optimized `getdents64`/`statx` walker can coexist behind one interface.
- **Deterministic byte attribution** — the same invocation against the same tree produces identical output (modulo elapsed time).

### Non-Goals
- Interactive TUI navigation (that's `ncdu`/`gdu`'s job).
- Quota enforcement, deletion, archiving, cross-file dedup detection.
- Network filesystems treated as a first-class case beyond "we won't panic" and the `-x` flag. We cannot guarantee non-hang against an unresponsive NFS mount (see § 10).

## 3. Compatibility Contract

Reference: GNU coreutils `du` 9.10.

### 3.1 Accounted bytes per object

The unit is bytes. "Disk" = `st_blocks × 512`. "Apparent" = `st_size`.

| Kind | Disk (default) | Apparent (`--apparent-size`) |
| --- | --- | --- |
| Regular file | `st_blocks × 512` | `st_size` |
| Symlink (no `-L`) | `st_blocks × 512` of the link inode | `st_size` of the link (length of target path) |
| Symlink (under `-L`) | accounted as its **target** (file / dir) | accounted as its target |
| Directory (self) | `st_blocks × 512` of the directory inode | **0** (matches `du --apparent-size`) |
| FIFO / socket / block / char device | `st_blocks × 512` (typically 0) | **0** (matches `du --apparent-size`) |

Each directory's row is its self-bytes plus the rolled-up bytes of its contents.

### 3.2 Hardlink and inode dedup (always)

Every accounted **non-directory leaf inode** — regular file, symlink, special file, and any `-L`-resolved file/special target — contributes to a global dedup map keyed by `(st_dev, st_ino)`. Directory aliases under `-L` use a separate visited-set (§ 3.6).

- **Default:** an inode's bytes are counted **exactly once** per invocation, attributed to the sighting whose `(FullPath, RootIdx)` is lexicographically smallest (§ 7.1). The `RootIdx` tie-break covers overlapping operands like `dude . SPEC.md`, where two roots produce sightings with the same normalized absolute path. Losing sightings still produce a row in output, but with 0 bytes.
- **`-l` / `--count-links`:** every sighting counts full bytes and full file-count (matches `du -l`).
- The dedup map is global across all roots in a single invocation.
- **We track every accounted leaf inode, not just `nlink > 1`.** Single-link inodes still need dedup under `-L` (multiple symlinks resolving to the same target), under overlapping operands, and across hardlinked symlinks (two symlinks sharing an inode).

### 3.3 Multiple roots

Roots are scanned **sequentially**, in command-line order. Parallelism is within a single root. Each root produces its own output section; the global dedup map carries between them.

### 3.4 Operand kinds

A root operand may be a directory, a regular file, or a symlink:

- **Directory:** walked normally; renders as a section header plus child rows.
- **Regular file / special:** the CLI stats it directly and feeds it to the reducer as a leaf root. No walk happens; one row appears in output.
- **Symlink as operand:** **not** dereferenced by default (matches `du`). Treated as a symlink leaf root, accounted per § 3.1. With `-L` (and only `-L` — we don't implement `-D`/`-H`), the link is dereferenced once at the operand and the target is walked or counted accordingly.

### 3.5 Exit codes

- `0` — success, including when permission errors caused some entries to be skipped.
- `1` — any root path was unreadable / non-existent, or invalid arguments.
- `2` — interrupted by SIGINT/SIGTERM. Partial output is rendered.
- `3` — I/O error writing output. `EPIPE` exits 0 (matches `du`).

### 3.6 Symlinks and filesystem boundaries

- **Default (no `-L`):** symlinks are not followed. The link inode itself is accounted (§ 3.1). Broken symlinks are fine (we never tried to stat the target).
- **`-L`:** symlinks are dereferenced via `Stat` (target-stat). Resolved file/special targets feed the leaf dedup map (§ 3.2). **Cycle detection** for directory targets uses an ancestor stack of `(dev, ino)` pairs that includes both every ancestor on the recursion path **and the current directory's own `(Dev, Ino)`** — so a self-loop like `/r/loop -> .` is caught at the current node. **Directory-alias dedup:** under `-L` only, a separate global visited-dirs set keyed by `(dev, ino)` prevents `/r/a` and `/r/link -> a` (different paths reaching the same directory inode) from both being walked and contributing self-bytes twice. The first arrival walks; subsequent arrivals are skipped with a `--verbose` note. The visited-dirs set is *only* used for directory targets under `-L`; it does not interfere with leaf-inode dedup.
- **`-L` with a broken symlink:** matches `du -L` — emit an error message ("cannot access X: No such file or directory"), increment the "other errors" counter, contribute 0 bytes. Not a fatal error.
- **`-x` / `--one-file-system`:** **only directories** on a different `st_dev` than the root are skipped. Non-directory entries with a different `st_dev` (e.g. file bind-mounts) are still accounted. The comparison is **per-root** (each root has its own `st_dev`).

## 4. User-Facing Features

| Feature | Flag(s) | First phase |
| --- | --- | --- |
| Human-readable IEC sizes (default) | `-h` / default | 1 |
| Raw bytes | `--bytes` | 1 |
| SI units | `--si` | 2 |
| Sort key | `--sort=size\|name\|count` | 2 |
| Reverse sort | `-r`, `--reverse` | 2 |
| Top-N | `-n N`, `--top N` | 1 |
| Polite permission errors | always on | 1 |
| Disable rollup | `--shallow` | 2 |
| Progress UI | default on TTY; `-q` / `--progress=…` | 2 |
| Tree output | `--tree`, `--depth N` | 3 |
| Inline size bars | `--bars` | 3 |
| Histograms | `--histo=size\|ext\|tree\|all` | 3 |
| Apparent size | `--apparent-size` | **1** (needed for test oracle) |
| Follow symlinks | `-L` | 2 |
| One filesystem | `-x` | 2 |
| Count each hardlink | `-l` | 2 |
| Excludes | `--exclude PATTERN` | 2 |
| JSON output | `--json` | 1 |
| Color | `--color=auto\|always\|never` | 2 |
| Walker choice | `--walker=auto\|linux\|stdlib` | 4 |
| io_uring backend | `--io-uring` | 5 |

`--bytes` is **purely a display format** (raw integer bytes); the accounting mode is controlled by `--apparent-size`. To compare with `du -b`, use `dude --bytes --apparent-size`. To compare with `du -B1` (disk usage), use `dude --bytes`.

### Default behavior (no flags)

```
$ dude /var/log
 12.3 GiB  /var/log/journal
  4.1 GiB  /var/log/audit
  1.2 GiB  /var/log/syslog     # direct-child files render as their own rows
    ...
─────────────────────────────────────────
 18.9 GiB total · 41,231 files · 2,310 dirs · 47 unreadable · 1.4s
```

## 5. CLI Surface

```
dude [flags] [path...]
```

If no path is given, defaults to `.`. Multiple paths are scanned sequentially (§ 3.3).

### Flag reference

```
Output
  -h, --human               Human-readable IEC sizes (default)              [P1]
      --bytes               Raw bytes (display format only)                 [P1]
      --si                  SI (1000) instead of IEC (1024)                 [P2]
      --sort=size|name|count   Sort key (default: size)                     [P2]
  -r, --reverse             Reverse sort order                              [P2]
  -n, --top N               Show only the top N entries per section         [P1]
      --shallow             Don't roll up subdirectories                    [P2]
      --tree                Tree output                                     [P3]
      --depth N             Max depth for tree output (default 3)           [P3]
      --bars                Inline size bars                                [P3]
      --histo=size|ext|tree|all   Append a histogram block                  [P3]
      --json                JSON output                                     [P1]
      --color=auto|always|never   Color mode                                [P2]

Traversal & accounting
  -x, --one-file-system     Skip subdirs on a different filesystem          [P2]
  -L, --dereference         Follow symlinks                                 [P2]
  -l, --count-links         Count each hardlink as separate (du -l)         [P2]
      --exclude PATTERN     Glob pattern; repeatable                        [P2]
      --apparent-size       Sum st_size (du --apparent-size)                [P1]

Performance
      --walker=auto|linux|stdlib   Walker implementation                    [P4]
      --workers N           Walker concurrency (default: NumCPU)            [P1]
      --io-uring            Enable io_uring backend if built in             [P5]

Diagnostics
  -q, --quiet               Suppress progress UI                            [P2]
      --progress=auto|always|never   Progress UI mode                       [P2]
      --version
      --verbose             Per-error logging on stderr (no shorthand: -v is --version)  [P1]
```

Before Phase 4, `--walker=auto` selects `stdlib`.

## 6. Architecture

### 6.1 Component diagram

```
┌─────────────────────────────────────────────────────────────────────┐
│                              CLI                                    │
│   parses flags, stats roots, drives roots sequentially, owns ctx    │
└───────────┬─────────────────────────────────────────┬───────────────┘
            │ per-root WalkRoot calls                 │ stats file roots,
            ▼                                         │ sends RootEntry
   ┌────────────────┐                                 ▼
   │   Walker       │   DirBatch         ┌───────────────────────┐
   │  (workers +    │───────────────────▶│       Reducer         │
   │   coordinator) │                    │  - tree of DirNodes   │
   └────────────────┘                    │  - inode dedup map    │
            │                            │  - histograms         │
            │ uses ctx, console writer   │  - counters           │
            ▼                            └───────────┬───────────┘
   ┌────────────────┐                                │ on quiescence:
   │ Console Writer │◀──────── progress ────────────┤  attribute hardlinks,
   │  (mu around    │                                │  post-order rollup
   │   stderr+UI)   │                                ▼
   └────────────────┘                       ┌────────────────┐
                                            │   Renderer     │
                                            │ (flat/tree/    │
                                            │  json/histo)   │
                                            └────────────────┘
```

**Key invariants vs v2:**

1. **One state owner.** Only the reducer mutates accounting state; `DirNode`/`Entry` have no synchronization.
2. **Walker per root.** Each command-line root produces its own `WalkRoot` call; the CLI waits for it to return before invoking the next.
3. **Two-phase reducer.** During the walk, the reducer streams batches into the tree but **does not commit hardlink attribution**. After the walk, a second pass picks the lexically-first sighting for each inode (§ 6.5).

### 6.2 Walker (worker pool with coordinator queue)

Per-root, the walker spins up a coordinator + N workers (default `runtime.NumCPU()`).

**Queue.** A coordinator-owned **unbounded** slice-backed FIFO of `DirJob` values, guarded by a `sync.Mutex` + `sync.Cond`. `Push` returns immediately (never blocks); `Pop` blocks until a job is available, the queue is closed, or `ctx` is done.

**In-flight invariant (must hold at every code point):**

> `inflight = (#jobs in queue) + (#workers currently processing a job)`

Workers maintain it as follows:

```
Pop a job J  →  inflight unchanged (Pop is destructive but worker is now processing it)
Process J, build DirBatch B(J), discover K subdirs:
    Emit B(J) to sink (may block on backpressure or ctx)
    // Parent's batch is now committed to the reducer's view.
    coord.AddInFlight(K)              // count children BEFORE pushing
    for c in children: coord.Push(c)  // non-blocking — queue is unbounded
coord.Done()                          // atomic decrement; if hits 0 and ctx-not-done, close queue
```

**Two ordering invariants together:**
- **Emit before push.** The parent's `DirBatch` reaches the sink before any of its children's `DirJob`s enter the queue. Combined with the FIFO sink, this guarantees the reducer sees a parent's batch before any of its children's — no lazy-create logic needed.
- **AddInFlight before Push.** A child is counted before it's poppable, so the coordinator can never observe `inflight == 0` while a child is still in transit between workers.

If `ctx` cancels between the emit-block and the push loop, the parent's batch is delivered (or the emit's select chose `ctx.Done()` and we abort) and no children are scheduled. Phase B and C still run over whatever the reducer collected (§ 6.5, § 7).

**Cancellation.** When the coordinator is created, it spawns a watcher goroutine:

```
go func() { <-ctx.Done(); coord.mu.Lock(); coord.cancelled = true; coord.cond.Broadcast(); coord.mu.Unlock() }()
```

`Pop` checks `cancelled` after every `Wait` and returns `(_, false)` if set. Workers exit on a `false` Pop. The coordinator does NOT wait for in-flight to reach zero on cancel — `WalkRoot` returns as soon as all worker goroutines exit. Jobs left in the queue are simply discarded. Batches already delivered to the sink continue to be processed by the reducer.

**Closure & sink buffer.** The sink channel is owned by the CLI: created once with a buffer of **1024 `DirBatch` values** (a ~1 MB cushion at typical batch sizes), shared across all `WalkRoot` calls, closed by the CLI after the final root completes. Backpressure beyond the buffer is correct behavior — it slows workers to match the reducer's throughput.

**Per-job processing.**
1. Open the directory; if `EACCES`/`EPERM`, route the path to the permission sentinel **and still emit a `DirBatch` with `Entries: nil`, `DirBytes: <pre-stat'd blocks from parent>`, `ErrSkipped: 1`, `ErrUnreadable: true`**. The unreadable directory still appears as a row with its own self-bytes.
2. Stream entries (Linux: `unix.Getdents` directly into a reusable buffer; stdlib: `(*os.File).ReadDir(batch)` in chunks).
3. For each entry, retrieve metadata via `Lstat` or `Statx`. Apply `-x` (dirs only, per § 3.6), `--exclude`, `-L`.
4. Accumulate a `DirBatch`. **Split at 4096 entries.** Big directories produce multiple batches with `Continued: true` on all but the last; the reducer attaches them all to the same `DirNode` keyed by `(RootIdx, DirPath)`. This bounds per-batch memory (§ 8).
5. **Send the batch(es) to the sink** (may block on backpressure or `ctx`).
6. **Then** for each subdirectory entry, `AddInFlight(1)` and `Push` a new `DirJob` carrying the **already-statted metadata** (path, dev, ino, blocks/size) **and the ancestor stack** (`append-copy(parent.Ancestors, parent.(Dev, Ino))`, where the copy is made so sibling pushes don't share backing storage). Pushes are non-blocking. The child worker uses the pre-statted metadata if its own `readdir` fails — so the row is preserved.

**`-L` cycle detection in the queue model.** We don't have actual recursion, so the "ancestor stack" travels in `DirJob.Ancestors` (§ 8). When `-L` is on and a symlink resolves to a directory target, the resolver checks the resolved `(dev, ino)` against **`Ancestors ∪ { (current job's Dev, Ino) }`** — including the current node catches self-loops like `/r/loop -> .`. A match means a cycle and the subtree is skipped (with a `--verbose` note). Ancestors are append-copied at push-time, so each `DirJob` carries an immutable snapshot of its own recursion path — no shared state, no locks.

**Directory-alias dedup under `-L` (§ 3.6).** Independently of cycle detection, when `-L` is on and a symlink resolves to a directory, the resolver consults the coordinator's `visitedDirs map[DevIno]bool` via a CAS-style `MarkVisited((dev, ino))` (returns `true` only when newly inserted). If already visited, the subtree is skipped — no new `DirJob`, no double-counted self-bytes. The set is empty/unused when `-L` is off.

```go
// AIDEV-NOTE: Cancellation invariant — never block on Push (queue is unbounded);
// always select on ctx in the sink send. AddInFlight precedes Push; Done() runs
// only after the batch is delivered (or ctx is done and we're bailing out).
type Coordinator struct {
    mu        sync.Mutex
    cond      *sync.Cond
    q         []DirJob
    inflight  int64
    cancelled bool
    closed    bool
}
```

### 6.3 Stat layer (metadata is always required)

Every accounted entry needs metadata: `st_blocks` (default), `st_size` (`--apparent-size`), `st_dev`+`st_ino` (dedup, `-x`), `st_mode` (classify). `d_type` from dirents only gives the kind hint — it carries no accounting fields and cannot replace `statx`/`Lstat`.

```go
type Walker interface {
    // WalkRoot drains a single root into the sink. The caller owns the sink
    // channel and closes it after the LAST WalkRoot for this run returns.
    // Returns when:
    //   - all jobs originating from this root have been processed and sent
    //     (clean completion), OR
    //   - ctx is cancelled (early return; batches in-flight to sink continue).
    WalkRoot(ctx context.Context, opts WalkOptions, root RootSpec, sink chan<- DirBatch) error
}

type RootSpec struct {
    Path  string
    Idx   int        // command-line position
    Dev   uint64     // statted by CLI before invocation (used by -x)
    Ino   uint64
    Blocks int64     // disk-mode bytes of the root itself
    Size  int64      // apparent-mode bytes of the root itself
    Kind  EntryKind
}

type WalkOptions struct {
    Workers        int
    FollowSymlinks bool      // -L
    OneFS          bool      // -x
    Exclude        []Glob
    ApparentSize   bool
    // CountLinks is NOT here — it's a reducer concern (dedup decision),
    // not a walker concern (walker always emits raw entries).
}
```

**Root preparation by the CLI** (before any walker call):

1. **Normalize:** each command-line operand is folded through `filepath.Abs` (which can return an error — fatal exit 1) then `filepath.Clean`. The result resolves trailing slashes, redundant separators, and `.`/`..` segments; relative paths become absolute. Normalization is **lexical only** — we do **not** call `filepath.EvalSymlinks`, because operand-symlink resolution is governed by `-L` per § 3.6, not by normalization.
2. **Stat:** by default the root is `Lstat`'d (so a symlink operand reports as a symlink — matches `du`). Under `-L`, the root is `Stat`'d (so a symlink operand dereferences to its target — matches `du -L`). The result populates `RootSpec.{Kind, Dev, Ino, Blocks, Size}`. The walker's initial `DirJob` for this root carries `Ancestors = []` (the root has no ancestors on its own recursion path).
3. **Dispatch:** if `Kind == KindDir`, invoke `walker.WalkRoot(ctx, opts, RootSpec, sink)`. Otherwise (file, symlink-not-followed, special), send a `RootEntry{Spec}` directly to the reducer via a small dedicated channel — no walker is invoked.
4. **Failure:** any stat error on a root operand is fatal: print the error and `os.Exit(1)`. Root-level errors are **not** sentinel-suppressed (§ 3.5).

Walker implementations:

- **`stdlib`** (`internal/walk/stdlib`, any OS, Phase 1): `(*os.File).ReadDir(batch)` + `os.Lstat`.
- **`linux`** (`internal/walk/linux`, `//go:build linux`, Phase 4): `unix.Getdents` directly into a reusable buffer; `unix.Statx` with `STATX_BASIC_STATS|STATX_BLOCKS` requesting only used fields. Phase 4 win comes from avoiding Go `DirEntry` allocation and minimizing the statx field mask, *not* from skipping statx.
- **`uring`** (`internal/walk/uring`, `//go:build linux && uring`, Phase 5): batched `statx` via `io_uring`.

### 6.4 Inode tracking

The reducer maintains `map[DevIno]*inodeRec` for every accounted **leaf inode** (regular file, symlink, special — any kind that isn't a directory; directories use the separate visited-dirs set in § 6.2):

```go
type inodeRec struct {
    Bytes     int64        // accounted bytes (disk or apparent, per opts)
    Sightings []sighting   // every observation; used by post-walk dedup pass
}
type sighting struct {
    Leaf    *LeafResult   // the leaf row that *would* own the bytes if attributed here (§ 6.5)
    RootIdx int           // for tie-breaking equal paths from overlapping operands
}
```

`Sighting.Leaf.FullPath` is the lexical key; `RootIdx` is the tie-break. Memory cost: ~96 bytes/inode + ~32 bytes/sighting. For 1M unique files with one sighting each, ~130 MB. We accept this as the cost of correct dedup. (Optimization opportunity later: skip tracking when `nlink == 1` AND `-L` is off AND CLI-verified non-overlapping roots. Out of scope for v3 unless benchmarks demand it.)

### 6.5 Reducer (two-phase, single owner)

A single goroutine consuming `DirBatch` values and `RootEntry` records.

**Phase A — streaming reduction (during walk):**

For each `DirBatch`:
1. Look up or create the `DirNode` keyed by `(RootIdx, DirPath)`. On creation, set `SelfBytes = DirBytes` and **initialize `OwnBytes = SelfBytes`** (so directory self-bytes are accounted from the start). Subsequent batches for the same `(RootIdx, DirPath)` — i.e. `Continued` batches from a split big directory — attach to the existing node without changing `SelfBytes`.
2. For each `Entry` (regardless of kind — file, symlink, special):
   - Create a `LeafResult`, append it to `DirNode.Leaves` if this node is within the render-depth window (see below). Append a `sighting{Leaf, RootIdx}` to `inodeRec.Sightings` keyed by `(Entry.Dev, Entry.Ino)`. Record `Bytes` on the rec on first sighting (all sightings of the same inode carry identical bytes, so order doesn't matter).
   - **Do not yet add `Entry.Bytes` to `DirNode.OwnBytes`** — Phase B does that after dedup is resolved.
3. Update enabled histograms' counts (byte-totals are reconciled in Phase B).
4. Update progress atomics.

For each `RootEntry` (file/symlink/special as a root operand): the reducer creates a synthetic root `DirNode` keyed `(RootIdx, RootSpec.Path)` with `SelfBytes = 0`, then appends a single `LeafResult` to its `Leaves` and records a sighting.

```go
type DirNode struct {
    Path       string
    RootIdx    int     // identity is (RootIdx, Path) — overlapping roots get separate trees
    Parent     *DirNode
    SelfBytes  int64   // directory inode's own blocks (or 0 for file/symlink roots)
    OwnBytes   int64   // initialized to SelfBytes; Phase B adds attributed leaf bytes
    OwnFiles   int64   // direct-child leaf count after Phase B
    Bytes      int64   // OwnBytes + sum(Children.Bytes) after Phase C rollup
    Files      int64
    Dev        uint64
    Children   []*DirNode
    Leaves     []*LeafResult  // for rendering; depth-bounded (see Leaf retention below)
    // No locks: only the reducer touches this.
}

type LeafResult struct {
    Name     string      // basename
    FullPath string      // full normalized path; used for lexical comparison in Phase B
    Kind     EntryKind
    Dev, Ino uint64
    Bytes    int64       // set by Phase B (0 for deduped-losers; full bytes for the owner, or every sighting under -l)
    Files    int64       // 0 or 1
    Parent   *DirNode    // back-pointer so Phase B can update parent.OwnBytes
}
```

**Leaf retention.** Every entry produces a `LeafResult` in memory during the walk (referenced from `inodeRec.Sightings`, so Phase B can update `Bytes`). For rendering, `DirNode.Leaves` is consulted only at depths the renderer will display: depth ≤ 1 for flat output (each root and its direct children), depth ≤ `--depth` for `--tree`. After Phase B, leaves deeper than the render window are dropped from `DirNode.Leaves` to bound peak memory — their bytes have already flowed into the parent's `OwnBytes`.

**Phase B — leaf attribution (after walk completes):**

When the sink channel closes and all batches are drained:

```
for each inodeRec R in the map:
    if --count-links:
        // -l: every sighting fully accounted
        for each s in R.Sightings:
            s.Leaf.Bytes = R.Bytes
            s.Leaf.Files = 1
            s.Leaf.Parent.OwnBytes += R.Bytes
            s.Leaf.Parent.OwnFiles += 1
    else:
        // Default: lexically-smallest (FullPath, RootIdx) owns; others contribute 0.
        owner := argmin(R.Sightings, by (s.Leaf.FullPath, s.RootIdx))
        owner.Leaf.Bytes = R.Bytes
        owner.Leaf.Files = 1
        owner.Leaf.Parent.OwnBytes += R.Bytes
        owner.Leaf.Parent.OwnFiles += 1
        for each other s in R.Sightings (s != owner):
            s.Leaf.Bytes = 0
            s.Leaf.Files = 0
            // parent.OwnBytes is NOT incremented for losing sightings
```

The tie-break is `(FullPath, RootIdx)`: paths compare first (handles in-tree hardlinks deterministically), `RootIdx` breaks ties for overlapping operands where two roots produce sightings with identical normalized paths. Run-to-run output is bit-identical regardless of `DirBatch` arrival order, given the same FS state and the same operands.

**Worked example 1 — hardlink across visible rows (single root):**

```
Tree (root = /r):
  /r/a/f   ← hardlink to inode X (st_blocks*512 = 100)
  /r/b/f   ← hardlink to inode X
  /r/c/g   ← regular file, 50 bytes
(directory self-bytes omitted for brevity)

Phase A (any DirBatch order):
  inodeRec[X] = {Bytes: 100, Sightings: [
                  {Leaf: <leaf "/r/a/f">, RootIdx: 0},
                  {Leaf: <leaf "/r/b/f">, RootIdx: 0}]}
  inodeRec[Y] = {Bytes:  50, Sightings: [
                  {Leaf: <leaf "/r/c/g">, RootIdx: 0}]}

Phase B (default):
  X → owner = argmin by (FullPath, RootIdx) = "/r/a/f"
       /r/a/f.Bytes = 100;  /r/a.OwnBytes += 100
       /r/b/f.Bytes =   0;  /r/b.OwnBytes += 0
  Y → /r/c/g.Bytes  = 50;  /r/c.OwnBytes += 50

Phase B (-l):
  X → /r/a/f.Bytes = 100; /r/b/f.Bytes = 100
      /r/a.OwnBytes += 100;  /r/b.OwnBytes += 100

Phase C: post-order roll-up of /r/a, /r/b, /r/c into /r.
```

**Worked example 2 — overlapping operands `dude . SPEC.md`** (run from `/home/sean/aix/dude`):

```
After CLI normalize + stat:
  Root 0:  /home/sean/aix/dude          (kind=dir)  → WalkRoot
  Root 1:  /home/sean/aix/dude/SPEC.md  (kind=file) → RootEntry

Phase A:
  Walk of root 0 produces a leaf for /home/sean/aix/dude/SPEC.md
  attached to root 0's DirNode for /home/sean/aix/dude.
  RootEntry for root 1 creates a synthetic root DirNode keyed
  (1, /home/sean/aix/dude/SPEC.md) with a single leaf at the same path.

  inodeRec[SPEC.md (dev,ino)] = {Bytes: N, Sightings: [
    {Leaf: <root-0 leaf, FullPath: ".../SPEC.md">, RootIdx: 0},
    {Leaf: <root-1 leaf, FullPath: ".../SPEC.md">, RootIdx: 1}]}

Phase B (default):
  Same FullPath → tie-break by RootIdx → 0 < 1 → root 0 owns.
    root-0 leaf.Bytes = N;  parent.OwnBytes += N
    root-1 leaf.Bytes = 0;  parent.OwnBytes += 0

Output:
  Section for `. `      (root 0): SPEC.md row shows full N bytes
  Section for `SPEC.md` (root 1): the file row shows 0 bytes
                                  (already counted in root 0)
```

This matches `du . SPEC.md`.

**Phase B on cancellation.** Under emit-then-push ordering (§ 6.2), a child's `DirBatch` never arrives before its parent's. On cancellation, some subtrees simply have no batches — those `DirNode`s never exist. Phase B and C then run over whatever was collected; partial output is internally consistent (deduped, rolled up) and the footer is marked `(interrupted)`.

**Phase C — rollup (after Phase B):**

Post-order traversal: `node.Bytes = node.OwnBytes + Σ child.Bytes`. `--shallow` skips Phase C and renders `OwnBytes`.

### 6.6 Histograms

All histograms live in the reducer struct. Each is updated in Phase A (for non-dedup'd entries) or Phase B (for dedup'd ones), so totals always reflect post-dedup state.

- `size`: array of `(count, bytes)` pairs over fixed buckets.
- `ext`: `map[string]*extStat` keyed by lowercased extension (capped at 8 chars; empty key for none). Extension is computed only when this histogram is enabled.
- `tree`: counts by depth (0..63, clamped) and by child-count bucket.

Disabling a histogram = the reducer skips that update; zero overhead.

### 6.7 Progress reporter

A `Progress` struct holds atomic counters and is updated once per `DirBatch` (one update per directory, not per file). A separate goroutine reads them on a 100 ms ticker and emits a line via the Console Writer.

Library: `github.com/schollz/progressbar/v3`. Auto-suppressed when `!isatty(stderr)`, `--quiet`, or `--progress=never`. Also suppressed under `--verbose` (per-entry logs conflict with single-line redraws).

### 6.8 Output formatter

Owned by the renderer, invoked once after Phase C. Inputs: the per-root list of result rows (each row is either a `DirNode` for directory roots/children or an `Entry` for file roots).

- `internal/render/flat.go` — sorted, human-formatted rows, optional inline bars.
- `internal/render/tree.go` — indented hierarchy, depth-limited.
- `internal/render/json.go` — stable JSON schema (§ 9.4).
- `internal/render/histo.go` — histogram blocks below the main output.

### 6.9 Console Writer & permission-error sentinel (per-run state)

```go
// AIDEV-NOTE: Per-run state, not package-global. Multiple invocations within
// one process (tests, library use) each get a fresh ConsoleWriter.
type ConsoleWriter struct {
    mu          sync.Mutex
    out, err    io.Writer
    isTTY       bool
    permOnce    sync.Once
    permSkipped atomic.Int64
}

func (c *ConsoleWriter) ReportPerm(path string) {
    c.permOnce.Do(func() {
        c.Errf("Unable to read %s, output will omit unreadable entries, use sudo for more complete output\n", path)
    })
    c.permSkipped.Add(1)
}

func (c *ConsoleWriter) Errf(format string, args ...any) { /* mu-guarded; clears progress line first */ }
func (c *ConsoleWriter) SetProgress(line string)         { /* mu-guarded */ }
```

The footer adds `· skipped N unreadable entries` if `permSkipped > 0`. `--verbose` bypasses the `sync.Once` and logs every error through the same `ConsoleWriter` (no torn lines).

**Root-level errors are not sentinel-suppressed.** Failure to stat any root operand is an immediate exit-1 with the error printed.

## 7. Concurrency Model

- **Scheduling:** coordinator-owned unbounded queue + fixed N workers per root. See § 6.2 for the deadlock-and-leak-safety invariants.
- **Linearization:** the reducer is the single linearization point. No shared mutable state crosses the walker→reducer boundary except `DirBatch` and `RootEntry` values.
- **Cancellation:**
  - `ctx` is cancelled (SIGINT or programmatic).
  - The coordinator watcher sees `ctx.Done()`, sets `cancelled`, broadcasts the Cond.
  - Workers exit their `Pop` calls with `false` and return.
  - `WalkRoot` returns (workers all exited).
  - The CLI breaks out of its per-root loop, closes the sink.
  - The reducer drains remaining batches, then runs Phase B and C with whatever state it has.
  - The renderer prints partial output with `(interrupted)` in the footer.
  - **Caveat:** a syscall already in the kernel cannot be `ctx`-cancelled. On an unresponsive NFS mount the affected worker may hang; the OS may eventually return. A second SIGINT triggers `os.Exit(130)`.
- **Channel ownership:** the CLI owns and closes the `DirBatch` sink. The coordinator owns and closes its job queue.
- **Memory model:**
  - Unbounded job queue: peak size ≈ pending-directory frontier. For a 50k-dir tree, ~50k×100B = 5MB.
  - Per-worker in-flight: one `DirBatch` per worker. Batches split at 4096 entries (§ 6.2), so a single batch is ≤ ~400 KB. The 1024-slot sink buffer holds up to ~400 MB worst-case if every slot is maximally full *and* the reducer is fully stalled; realistic steady state is far lower because the reducer is single-threaded and drains promptly.
  - Inode tracker: ~160 bytes × unique-accounted-inodes. For 1M files, ~160 MB.
  - Total: low hundreds of MB for million-file trees. **Documented; not a target for further optimization unless benchmarks demand it.**

### 7.1 Determinism

Hardlink attribution is deterministic because Phase B (§ 6.5) compares `(FullPath, RootIdx)` in a single post-walk step. `DirBatch` arrival order during Phase A does not influence the final attribution — `inodeRec.Bytes` is set on first sighting, but all sightings of the same inode have identical accounting bytes (`st_blocks` or `st_size` of the same inode), so this is order-independent.

The `RootIdx` tie-break disambiguates overlapping operands where two roots produce sightings with identical normalized paths (e.g. `dude . SPEC.md`). Without it, lexical comparison on equal strings has no answer.

Single-sighting leaves, directory self-bytes, and non-followed symlinks are order-independent by construction.

**Visited-dirs determinism under `-L`.** Two paths to the same directory inode are not both walked — only the first arrival. "First" is determined by which worker reaches `MarkVisited((dev, ino))` first, which depends on scheduling. This *does* affect determinism: which alias was walked is arrival-order-dependent. However, the *bytes* accounted are identical either way (same inode, same self-bytes, same contents), so totals and aggregates are order-independent. Only which alias is shown as the "owner" of the directory's bytes in per-row output may vary. **For Phase 2's `-L` fixtures this is documented as expected: dir-alias rows may swap between runs even though totals match.**

For runs without `-L` (and no overlapping operands producing identical-path sightings), output is bit-identical across runs given the same FS state.

## 8. Data Structures

```go
// internal/model

type EntryKind uint8
const (
    KindFile EntryKind = iota
    KindDir
    KindSymlink
    KindSpecial
)

type Entry struct {
    Name    string    // basename
    Kind    EntryKind
    Dev     uint64
    Ino     uint64
    Nlink   uint32    // informational; not used to gate dedup
    Mode    os.FileMode
    Bytes   int64     // st_blocks*512 OR st_size, per WalkOptions.ApparentSize
}

type DirBatch struct {
    DirPath       string
    DirDev        uint64
    DirIno        uint64    // for -L cycle detection
    DirBytes      int64     // self-blocks of the directory itself
    Depth         int       // 0 = root
    RootIdx       int
    Entries       []Entry   // file/symlink/special children (NOT subdirs); ≤4096 per batch
    SubdirCount   int       // count only; subdirs come as their own batches
    Continued     bool      // true for all but the last batch when a big dir is split (§ 6.2)
    ErrSkipped    int       // perm/IO errors in this dir
    ErrUnreadable bool      // true if readdir itself failed (Entries is empty
                            // but DirBytes is still valid)
}

type RootEntry struct {
    Spec  RootSpec  // from CLI's pre-stat
    // No path-walk; this is a single accounted object.
}

type DevIno struct {
    Dev uint64
    Ino uint64
}

type DirJob struct {
    Path      string
    Dev       uint64
    Ino       uint64
    Blocks    int64       // pre-statted from parent's enumeration; used if our own readdir fails
    Size      int64
    Depth     int
    RootIdx   int
    Ancestors []DevIno    // immutable snapshot of ancestor (dev,ino) pairs on the recursion path
}
```

A 1M-file tree with avg fanout 20 ⇒ ~50k batches, not 1M events.

## 9. Output Specifications

### 9.1 Flat (default)

```
SIZE      [BAR]    PATH
12.3 GiB  █████░  /var/lib/docker
 4.1 GiB  ██░░░░  /var/log
   3.2 MiB         /var/log/syslog       # files-as-rows
─────────────────────────────────────────
17.6 GiB total · 1,204,332 files · 14,221 dirs · 47 unreadable · 2.1s
```

### 9.2 Tree (`--tree --depth N`)

```
12.3 GiB  /var/lib/docker
 ├── 8.1 GiB  overlay2
 │    ├── 3.0 GiB  abc123…
 │    └── 2.0 GiB  def456…
 └── 2.0 GiB  volumes
 4.1 GiB  /var/log
 ...
```

### 9.3 Histograms

```
File size distribution (1,204,332 files, 17.6 GiB):
  <1 KiB         412,109  ███████████░░░░░░░░  0.3 GiB
  ...

Top extensions:
  .log           54.2%   9.5 GiB   312,002 files
  ...

Tree shape:
  depth 0       1 dirs
  ...
  fanout ≥100  485 dirs   ← potential trouble spots
```

### 9.4 JSON (`--json`, Phase 1)

```json
{
  "schema": 1,
  "roots": ["/var/log"],
  "started_at": "2026-05-26T10:00:00Z",
  "elapsed_ms": 2103,
  "totals": {
    "bytes": 18923456789,
    "files": 41231,
    "dirs": 2310,
    "skipped_unreadable": 47,
    "other_errors": 0
  },
  "entries": [
    {"path": "/var/log/journal", "kind": "dir", "bytes": 13201234567, "files": 312, "own_bytes": 4096},
    {"path": "/var/log/syslog",  "kind": "file", "bytes": 3284992, "files": 1, "own_bytes": 3284992}
  ],
  "histograms": { /* present only if requested */ }
}
```

## 10. Error Handling

| Class | Behavior |
| --- | --- |
| Root unreadable / non-existent | **Exit 1**, explicit error message. No partial output. |
| `EACCES`/`EPERM` mid-walk | Sentinel (§ 6.9). Counted; first one printed; the dir's row still appears with its self-bytes. |
| `ENOENT` mid-walk (race) | Silently skipped; counted; visible under `--verbose`. |
| `-L` cycle | Skipped via ancestor stack; `--verbose` logs it. |
| `-L` broken symlink | Error message printed (per `du -L`); counted; contributes 0 bytes. |
| `-x` directory cross-device | Subdir silently skipped. |
| Stalled NFS | One worker blocks in-syscall; other workers continue. Second SIGINT exits 130. Documented limitation. |
| Other walk error | Counted; footer reports `· N other errors (use --verbose)`. |
| Output write `EPIPE` | Exit 0 (matches `du`). |
| Output write other | Exit 3. |

## 11. Testing Strategy

### 11.1 Fixtures

A Go-built fixture generator (`internal/testfix`) creates each test tree from a declarative spec and **precomputes the expected per-row and total bytes** for both disk-usage and apparent-size modes. The precomputation is the *oracle* for per-row equality on fixtures with hardlinks.

Fixtures cover:
- Regular files of varied sizes (including zero-byte and sparse).
- Empty directories.
- Direct-child files at the root.
- Symlinks: to file, to dir, broken, cycle under `-L`.
- Hardlinks: within one subtree, across visible rows, across roots.
- Overlapping operands (e.g., `dude . SPEC.md`).
- Special files (FIFOs created at test setup).
- An unreadable directory (`chmod 0`, restored in `t.Cleanup`).
- A file-as-root operand.
- A symlink-as-root operand (both with and without `-L`).

### 11.2 Oracles

| Property | Oracle |
| --- | --- |
| Grand totals (disk, no hardlinks) | `du -B1 <explicit operands>` |
| Grand totals (disk, with hardlinks) | `du -B1 <operands>` |
| Grand totals (apparent) | `du -b <operands>` (= `du --apparent-size --block-size=1`) |
| Per-row equality (no hardlinks) | `du -B1` and `du -b` per operand |
| Per-row equality (hardlinks present) | `internal/testfix` precomputed table — `du` does not promise lexical attribution |
| Stable run-to-run | run `dude --json` ten times, expect bit-identical |

### 11.3 Other tests

- **Walker conformance:** both `stdlib` and `linux` produce the same **normalized JSON** (`--json --bytes --apparent-size` sorted by path) for the same input. We do not compare raw event streams.
- **Property tests** (`testing/quick`): random tree → root rolled-up bytes equal Σ(unique accounted bytes) + Σ(dir self-bytes).
- **Cancellation tests:** spawn `dude` against a tree, SIGINT mid-walk, verify exit 2 with partial output and no goroutine leaks (`goleak`).
- **Coordinator queue tests:** random schedules push/pop and assert no-deadlock, no in-flight leak, and correct close-on-quiescence.
- **Race CI:** `go test -race ./...` on every push.
- **Fuzzing** (Phase 2+): formatter and JSON renderer.
- **CI:** Linux runners; macOS build-only smoke to catch `//go:build linux` mistakes.

## 12. Performance Targets

Reference dataset: ~1,000,000 files in ~50,000 dirs, total ~50 GiB, local SSD. Benchmarks live in `bench/` and run on a **dedicated bench host** (not CI).

| Phase | Tracked goal vs `du -sh` (warm) | Tracked goal vs `du -sh` (cold) |
| --- | --- | --- |
| Phase 1 (stdlib walker) | ~1.5–2× | ~1.1–1.4× |
| Phase 4 (`getdents64`/`statx`) | ~3–5× | ~1.5–2× |
| Phase 5 (`io_uring`, optional) | ~5–8× | ~2–3× |

These are tracked goals, not CI gates.

## 13. Implementation Phases

Each phase ends with: passing tests, updated docs, working binary, `CHANGELOG.md` entry, no `go test -race` failures.

### Phase 0 — Scaffold
- `go mod init github.com/jafo/dude`.
- Directory layout: `cmd/dude/`, `internal/{walk,model,reduce,histo,render,units,progress,console,errs,testfix}/`.
- `Makefile`, `.golangci.yml`, GitHub Actions (lint + race tests + macOS build-only), `LICENSE` (Creative Commons CC0 1.0), `README.md` stub linking to this spec.
- Cobra wired with `--version`.
- **DoD:** `go build ./...` and `go test ./...` green; `dude --version` prints.

### Phase 1 — MVP: correctness-first walker & exact-testable output
- `internal/walk/stdlib`: parallel walker with coordinator queue + cancellation watcher (§ 6.2).
- Stat layer using `os.Lstat`; `RootSpec` pre-stat for each root.
- Reducer with two-phase model (Phase A streaming, Phase B hardlink attribution, Phase C rollup).
- File-as-root and symlink-as-root operand support.
- Permission sentinel + per-run console writer.
- Flat formatter, sort by size desc, IEC + `--bytes`, `--top N`, `--apparent-size`.
- `--json` output (schema v1).
- `internal/testfix` fixture generator with per-row precomputation.
- **DoD:**
  - On every fixture: `dude --json --bytes` totals match `du -B1` (explicit operand list); `dude --json --bytes --apparent-size` totals match `du -b`. Includes the overlapping-operands fixture (`dude . F` where `F` is also walked as a child of `.`).
  - Per-row equality with `du` on hardlink-free fixtures.
  - Per-row equality with `testfix` precomputed oracle on hardlink fixtures (including the overlapping-operands case, where `testfix` predicts the `RootIdx`-tiebreak outcome).
  - 10×-rerun bit-identical output (without `-L`).
  - `goleak`-clean cancellation tests.

### Phase 2 — Ergonomics & du-flag parity
- Progress UI via `schollz/progressbar/v3` through the console writer.
- `--shallow`, `-x`, `-L` (with ancestor-cycle guard), `-l`.
- `--exclude` (glob via `doublestar/v4`).
- `--si`, `--sort`, `--reverse`, `--color`.
- **DoD:** `-L`/`-l`/`-x` combinations match `du` on fixtures; piped output stable (no ANSI / no progress).

### Phase 3 — Tree view & histograms
- `--tree --depth N`, `--bars`.
- `--histo=size|ext|tree|all` — wired inside the reducer.
- **DoD:** golden tests for tree output; histograms validated against fixtures with known distributions.

### Phase 4 — Linux fast path
- `internal/walk/linux`: `unix.Getdents` + `unix.Statx` (minimal field mask).
- `--walker=auto|linux|stdlib`; conformance tests vs `stdlib` (normalized JSON equality).
- Benchmark numbers recorded on dedicated host.

### Phase 5 — Stretch: `io_uring`
- `internal/walk/uring` behind `//go:build linux && uring`.
- Batched `statx` submission; runtime detection with silent fallback.
- Opt-in via `--io-uring`.

## 14. Dependencies

| Purpose | Package | Phase |
| --- | --- | --- |
| Syscalls | `golang.org/x/sys/unix` | 4+ |
| CLI parsing | `github.com/spf13/cobra` | 0 |
| Progress | `github.com/schollz/progressbar/v3` | 2 |
| Glob excludes | `github.com/bmatcuk/doublestar/v4` | 2 |
| Color | `github.com/fatih/color` *or* hand-rolled ANSI | 2 |
| Goroutine leak detection (tests only) | `go.uber.org/goleak` | 1 |
| Optional io_uring | TBD (e.g. `github.com/iceber/iouring-go`) | 5, build-tagged |

## 15. Open Questions

- **Merged-root mode** (`--merge`): out of scope for Phases 1–5.
- **Inode-tracking optimization:** if benchmarks show the 160 MB / 1M-files cost is painful, add a fast path that skips tracking when `nlink == 1` AND no `-L` AND CLI verified non-overlapping roots.
- **Snapshot/diff mode:** out of scope.
- **Windows support:** stdlib walker should build; `du`-compat undefined on NTFS. Deferred.
- **Bench-host CI:** running the perf suite needs a dedicated host. Manual until that exists.

## 16. Changelog

- **v3.2.1:** Tactical scaffolding decisions (no design changes).
  - Go floor bumped from 1.23 to 1.26 to match Go's current support window (1.23 is past security support as of 2026-05-26).
  - Phase 1 `--verbose` is now long-only (no `-v` shorthand). Reason: Cobra auto-binds `-v` to `--version`; we kept `-v` on `--version` for ergonomic consistency with `dude --version`.
- **v3.2:** Address codex v3.1 review.
  - **Universal leaf dedup:** every accounted non-directory inode (regular file, symlink, special) enters the dedup map. Previously only regular files and `-L` targets did, leaving hardlinked symlinks/specials double-counted (§ 3.2, § 6.4).
  - **Phase A initializes `OwnBytes = SelfBytes`** at `DirNode` creation. Previously self-bytes were never added to the rollup (§ 6.5).
  - **`LeafResult` type and `DirNode.Leaves` slice** for rendering direct-child file rows and per-row hardlink attribution; sightings now reference `LeafResult` instead of `DirNode` (§ 6.5, § 8).
  - **Per-root `DirNode` identity:** trees are keyed by `(RootIdx, Path)`; overlapping operands like `dude . SPEC.md` produce separate trees sharing the inode dedup map (§ 6.5).
  - **`(FullPath, RootIdx)` tie-break in Phase B** for equal-path sightings from overlapping operands (§ 6.5, § 7.1).
  - **`-L` cycle check includes the current node:** previously a self-loop `/r/loop -> .` would slip past `Ancestors` (§ 3.6, § 6.2).
  - **`-L` directory-alias dedup:** a global `visitedDirs` set prevents `/r/a` and `/r/link -> a` from contributing self-bytes twice (§ 3.6, § 6.2).
  - **Step ordering pinned: emit-before-push.** Removes pseudocode contradiction; guarantees reducer sees parents before children (§ 6.2).
  - **`Continued` batches:** big directories split at 4096 entries; bounds per-batch memory (§ 6.2, § 8).
  - **`filepath.Abs` error handling and lexical-only normalization** documented (§ 6.3).
  - **Overlapping-operands worked example** added (§ 6.5).
  - Memory model updated for split-batch sizes (§ 7).
- **v3.1:** Resolve open decisions and fill spec gaps.
  - **CLI library:** cobra (§ 14).
  - **License:** Creative Commons CC0 1.0 (header, § 13 Phase 0).
  - **Sink buffer size:** 1024 `DirBatch` values (§ 6.2).
  - **`-L` cycle detection in queue model:** `DirJob` carries `Ancestors []DevIno`; subdirs inherit `parent.Ancestors ++ parent.(Dev, Ino)` (§ 6.2, § 8).
  - **Root canonicalization & pre-stat:** explicit CLI steps (`filepath.Clean` + `filepath.Abs`; `Lstat` default, `Stat` under `-L`; stat-failure ⇒ exit 1) (§ 6.3).
  - **Phase B on cancel:** Phases B and C still run; partial output is internally consistent (§ 6.5).
  - **Worked example of Phase B:** added (§ 6.5).
- **v3:** Address codex v2 review.
  - **Hardlink attribution rewritten** as a two-phase reducer (Phase A streams, Phase B picks lexically-smallest path post-walk). Run-to-run identical output now mathematically guaranteed regardless of batch arrival order (§ 6.5, § 7.1).
  - **Cancellation made deadlock-safe.** Coordinator has a ctx-watcher that broadcasts on the Cond; cancellation drops queued jobs and returns `WalkRoot` once workers exit; in-flight invariant documented (§ 6.2, § 7).
  - **Compatibility contract corrected:** apparent-size for dirs/specials is 0 (matches `du`); `--bytes` redefined as display-only; `--apparent-size` promoted to Phase 1; Phase 1 DoD uses dual oracle (`du -B1` for disk, `du -b` for apparent) (§ 3.1, § 4, § 13).
  - **Symlink and `-L` semantics corrected:** operand symlink no longer auto-dereferenced; broken `-L` symlink is an error per `du -L`; `-x` is directory-only per GNU (§ 3.4, § 3.6).
  - **`nlink>1` optimization dropped.** All accounted inodes tracked because dedup applies under `-L`, overlapping operands, and even single-link inodes (§ 3.2, § 6.4).
  - **Unreadable child dir still emits a row** via `DirBatch{ErrUnreadable: true, DirBytes: <pre-stat'd>}` so the row appears with self-bytes (§ 6.2, § 8).
  - **File-as-root and symlink-as-root** supported via CLI pre-stat + `RootEntry` path (§ 3.4, § 6.3, § 6.5).
  - **Walker API**: `WalkRoot(ctx, opts, RootSpec, sink)`; CLI drives roots sequentially with a shared persistent reducer (§ 3.3, § 6.3).
  - **Per-run state for permission sentinel**; no package globals (§ 6.9).
  - Typos fixed: `fstatatat` → `fstatat`; stale `§5.5` reference removed.
- **v2:** First Codex review pass.
- **v1:** Initial draft.
