# dude — Fast Parallel Disk Usage in Go

> **Status:** Design v3.3 (Phase 0 complete; Phase 1 not yet started)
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

The CLI vocabulary stays close to `du` (`-h`, `-x`, `-L`, `-l`, `--apparent-size`) and the size accounting matches GNU coreutils `du` 9.x **in the sum of per-operand totals** under the contract in § 3. `du` and `dude` both dedup inodes (leaves and directories) across overlapping operands so the global accounting agrees; we differ in two presentation details (§ 3.3): the attribution rule (`du` first-walked-wins, `dude` lex-smallest-path-wins) and the rendering of fully-overlapped operands (`du` suppresses them from output; `dude` shows them as 0-byte rows so the operand list is preserved). With `-l` (§ 3.2), neither tool dedups across operands — each operand reports its full tree, leaves and dir self-bytes alike. Per-row equality with `du` is offered as a goal only for non-overlapping, hardlink-free fixtures (§ 11).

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

Every accounted **non-directory leaf inode** — regular file, symlink, special file, and any `-L`-resolved file/special target — contributes to a global dedup map keyed by `(st_dev, st_ino)`. **Directory inodes are deduped separately** by a parallel map; both maps live in the reducer and both pick owners by lexical `(path, RootIdx)` tie-break in Phase B (§ 6.5) — where `path` is `LeafResult.FullPath` for leaves and `DirNode.Path` for directories (both are full normalized absolute paths, just named differently on each record type).

- **Default:** an inode's bytes are counted **exactly once** per invocation, attributed to the sighting whose `(path, RootIdx)` is lexicographically smallest (§ 7.1) — where `path` is `LeafResult.FullPath` for leaf sightings and `DirNode.Path` for directory sightings. The `RootIdx` tie-break covers overlapping operands like `dude . SPEC.md`, where two roots produce sightings with the same normalized absolute path. Losing sightings still produce a row in output, but with 0 bytes.
- **`-l` / `--count-links`:** every sighting counts full bytes and full file-count (matches `du -l`).
- The dedup map is global across all roots in a single invocation.
- **We track every accounted leaf inode, not just `nlink > 1`.** Single-link inodes still need dedup under `-L` (multiple symlinks resolving to the same target), under overlapping operands, and across hardlinked symlinks (two symlinks sharing an inode).

### 3.3 Multiple roots

Roots are scanned **sequentially**, in command-line order. Parallelism is within a single root. Each root produces its own output section; the global dedup maps (`leafInodes` *and* `dirInodes`) carry between them.

**Overlapping operands.** When operands overlap (e.g. `dude /r /r/sub`, or `dude . SPEC.md` where SPEC.md is also a child of `.`), every accounted inode — leaf *and* directory — is attributed to exactly one root via Phase B's lex-`(path, RootIdx)` tiebreak (§ 3.2 path-naming convention; § 6.5 algorithm). The resulting **sum of per-operand totals equals the sum GNU `du` would print for the same arguments**: both tools dedup inodes (leaves and dirs) across operands. We differ from `du` in two presentation details:

1. **Attribution rule.** `du` attributes overlap to whichever operand walks first; `dude` attributes to whichever sighting has the lex-smaller `(path, RootIdx)`. The accounting agrees on totals; the rule differs in *which* operand row shows the bytes when ordering disagrees with lex order (e.g. `du /b /a` gives `/b` walked first; `dude /b /a` gives `/a` lex-smaller).
2. **Rendering of fully-overlapped operands.** `du` omits an operand from output when it has nothing new to contribute (e.g. `du /r /r/sub` shows only `/r`); `dude` always renders one section per operand, with a 0-byte row when the operand was fully attributed elsewhere. This keeps the output's operand list stable for scripts and JSON consumers.

**With `-l` / `--count-links` (§ 3.2):** neither tool dedups across operands. Each operand independently reports its full tree (leaves *and* dir self-bytes). The lex-tiebreak *owner selection* is skipped under `-l`; the `leafInodes`/`dirInodes` maps are still populated and iterated — Phase B.1/B.2's `-l` branches just hand every sighting full bytes instead of picking one owner (§ 6.5).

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
- **`-L`:** symlinks are dereferenced via `Stat` (target-stat). Resolved file/special targets feed the leaf dedup map (§ 3.2). **Cycle detection** for directory targets uses an ancestor stack of `(dev, ino)` pairs that includes both every ancestor on the recursion path **and the current directory's own `(Dev, Ino)`** — so a self-loop like `/r/loop -> .` is caught at the current node. **Directory-inode dedup** (always on, not `-L`-specific): a reducer-owned `dirInodes` map keyed by `(dev, ino)` tracks every walked directory, regardless of whether `-L` is in effect. Multiple paths reaching the same directory inode — overlapping operands like `dude /r /r/subdir` (Phase 1) and symlink aliases like `/r/a` plus `/r/link -> a` under `-L` (Phase 2) — each register a sighting. Phase B.1 picks one owner per dir-inode by lexical `(Path, RootIdx)` tie-break (symmetric to the leaf-attribution tie-break `(FullPath, RootIdx)`); the owner's row carries the directory's self-bytes, the others render with 0 self-bytes (§ 6.5). Order-independent, no MarkVisited race.
- **`-L` with a broken symlink** (encountered during a walk, i.e. not a root operand): matches `du -L` — emit an error message ("cannot access X: No such file or directory"), increment the "other errors" counter, contribute 0 bytes. Not a fatal error. **A broken `-L` symlink given as a *root* operand**, by contrast, is a root-stat failure and is fatal (exit 1 per § 3.5 / § 6.3 step 4) — matching `du -L broken-symlink` behavior.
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
   └────────────────┘                    │  - leafInodes map     │
            │                            │  - dirInodes  map     │
            │ uses ctx, console writer   │  - histograms         │
            ▼                            │  - counters           │
   ┌────────────────┐                    └───────────┬───────────┘
   │ Console Writer │◀──── progress ────────────────┤  on quiescence:
   │  (mu around    │                                │  Phase B.1 (dirs),
   │   stderr+UI)   │                                │  Phase B.2 (leaves),
   └────────────────┘                       ┌────────────────┐
                                            │   Renderer     │
                                            │ (flat/tree/    │
                                            │  json/histo)   │
                                            └────────────────┘
```

**Key invariants vs v2:**

1. **One state owner.** Only the reducer mutates accounting state; `DirNode`/`Entry` have no synchronization.
2. **Walker per root.** Each command-line root produces its own `WalkRoot` call; the CLI waits for it to return before invoking the next.
3. **Two-phase reducer.** During the walk (Phase A), the reducer streams batches into the tree but **does not commit any attribution** — `OwnBytes` stays at 0 for every `DirNode`. After the walk, Phase B.1 picks one owner per directory inode and B.2 picks one owner per leaf inode, both by lexical `(path, RootIdx)` (§ 6.5). Phase C then rolls up.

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

**Cancellation.** `WalkRoot` derives a per-call child context `walkCtx, walkCancel := context.WithCancel(ctx)` and `defer walkCancel()` at the top so a clean return always cancels the child. The watcher goroutine listens on `walkCtx.Done()` rather than the caller's `ctx`, so it exits on either external cancellation *or* normal completion (no goroutine leak on clean walks):

```
go func() { <-walkCtx.Done(); coord.mu.Lock(); coord.cancelled = true; coord.cond.Broadcast(); coord.mu.Unlock() }()
```

`Pop` checks `cancelled` after every `Wait` and returns `(_, false)` if set. Workers exit on a `false` Pop. The coordinator does NOT wait for in-flight to reach zero on cancel — `WalkRoot` returns as soon as all worker goroutines exit (and `defer walkCancel()` reaps the watcher). Jobs left in the queue are simply discarded. Batches already delivered to the sink continue to be processed by the reducer.

**Closure & sink buffer.** The sink is a `chan ReducerInput` (sealed union of `DirBatch` and `RootEntry`; see § 6.3) owned by the CLI: created once with a buffer of **1024 entries** (a ~1 MB cushion at typical batch sizes), shared across all `WalkRoot` calls *and* the CLI's direct `RootEntry` sends, closed by the CLI after the final root operand has been dispatched (walker returned or `RootEntry` sent). Backpressure beyond the buffer is correct behavior — it slows workers to match the reducer's throughput.

**Per-job processing.**
1. Open the directory. **For a non-root job** (depth ≥ 1) that fails to open: classify the error and emit a single final DirBatch.
   - `EACCES`/`EPERM`: route the path to the permission sentinel (first occurrence) and emit `DirBatch` with `Entries: nil`, `DirBytes: <pre-stat'd blocks from parent>`, `Errs: ErrCounts{PermDenied: 1}`, `ErrUnreadable: true`. The unreadable directory still appears as a row with its own self-bytes.
   - `ENOENT` (directory deleted between parent enumeration and our open): emit `DirBatch` with `Entries: nil`, `Errs: ErrCounts{NotFound: 1}`, `ErrUnreadable: false`. No sentinel. The reducer creates the `DirNode` (Phase A is unconditional on a batch arriving) but it has no `Leaves` and never grows children, so it rolls up to 0 bytes in Phase C; the row may still appear in output as a 0-byte line with the path. The user signal is the "N disappeared" footer count (`--verbose` expands per-path).
   - Other I/O error: emit `DirBatch` with `Entries: nil`, `Errs: ErrCounts{Other: 1}`, `ErrUnreadable: false`.

   **For a root job** (depth = 0) that fails to open with *any* error: report the error back to the CLI synchronously (see § 6.3); the CLI prints the error and exits 1 — no partial output for that root. This matches § 3.5 / § 10 ("root unreadable → exit 1") and prevents a "root looked readable on `stat` but turned out to be unenumerable" race from masquerading as a successful but empty walk.
2. Stream entries (Linux: `unix.Getdents` directly into a reusable buffer; stdlib: `(*os.File).ReadDir(batch)` in chunks).
3. For each entry, retrieve metadata via `Lstat` or `Statx`. Apply `-x` (dirs only, per § 3.6), `--exclude`, `-L`. **Compute `Entry.Bytes` per § 3.1's mode table**: regular files use `st_blocks*512` (disk) or `st_size` (apparent); symlinks (without `-L`) use the link inode's `st_blocks*512` or `st_size`-of-target-path; specials (FIFO/socket/block/char) use `st_blocks*512` (disk) or **0** (apparent). The walker is the only component that knows the mode (via `WalkOptions.ApparentSize`) and is responsible for emitting the correct value — the reducer treats `Entry.Bytes` as opaque. Apply the same rule to **`DirBatch.DirBytes`**: `st_blocks*512` of the directory inode in disk mode, **0** in apparent mode (matches `du --apparent-size` on directories). **Metadata errors are classified into the worker's running `ErrCounts`:**
   - `EACCES`/`EPERM` → `PermDenied++` *and* route the path to the permission sentinel (`ConsoleWriter.ReportPerm`) — see § 6.9 for the single-source-of-truth note: `ErrCounts.PermDenied` from `DirBatch`es is the authoritative count for the footer/JSON; the sentinel just gates the first-time error message.
   - **Under `-L`, a broken symlink** (target `Stat` returns `ENOENT`): treated as a user-facing diagnostic — emit the explicit error message per § 3.6 (non-root case) and increment `Other++`, *not* `NotFound`. `NotFound` is reserved for the deletion-race case where an entry vanishes between `readdir` and `Lstat`/`Statx`.
   - Non-`-L`-target `ENOENT` (race with deletion) → `NotFound++`.
   - Anything else → `Other++`.
   The entry whose stat failed is dropped (no `LeafResult`); the working `ErrCounts` rides on whichever next batch we emit.
4. **Stream entries into a working `DirBatch`.** Non-directory entries (file/symlink/special) go into `Entries`; directory entries go into a per-job `pendingSubdirs` list (not into `Entries`, see § 8). **When the working batch reaches 4096 entries, emit it with `Continued: true` and immediately start a fresh one** — don't hold all chunks in memory until end-of-dir. Each emit is a separate send to the sink (may block on backpressure or `ctx`). The reducer attaches all chunks of the same `(RootIdx, DirPath)` to the same `DirNode`. Streaming caps the worker's per-job **leaf-batch** memory at ~400 KB and spreads leaf backpressure across the directory. Subdir metadata accumulates in `pendingSubdirs` (~80 bytes per subdir, not flushed until step 6); typical fanouts (<1k subdirs) add <80 KB, while pathologically wide directories (≫10⁵ subdirs in one node) can exceed this — accepted as a documented edge case rather than streamed because subdir scheduling has to wait for the parent's final batch (see step 6 and § 6.2 ordering).
5. **End of enumeration.** Three cases; each emits the final batch with the working `ErrCounts` accumulated during step 3 (any per-entry stat errors) plus any extra increment from the readdir outcome:
   - **(5a) Successful enumeration** (readdir returned EOF cleanly). Emit a final batch with `Continued: false`, `Entries: <unflushed tail of working batch, possibly nil>`, `SubdirCount: len(pendingSubdirs)`, `Errs: <working ErrCounts>`, `ErrUnreadable: false`. **This applies to every successfully enumerated directory** — root or not, empty or not — so the reducer always creates the `DirNode` and registers the `(dev, ino)` sighting (§ 6.5). An exact-4096 directory emits the final-batch chunk with `Entries: nil`; an empty directory emits a single final batch with `Entries: nil`.
   - **(5b) `EACCES`/`EPERM` mid-readdir** (directory was openable but enumeration refused). Depth determines the response. For **non-root** jobs: bump `working.PermDenied++`, then emit the final batch with `Continued: false`, `Entries: <unflushed tail only — previously flushed entries are already in earlier Continued batches, never duplicated>`, `Errs: <working ErrCounts>`, `ErrUnreadable: true`. When `ErrUnreadable: true`, `DirBytes` is still valid (pre-stat'd from the parent's enumeration), and the directory still appears as a row. For **root** jobs (depth = 0): abort the walk and report the error back to the CLI synchronously — the CLI exits 1 (§ 3.5 / § 10). No final batch is emitted in the root-abort case.
   - **(5c) Other readdir error mid-enumeration**. Bump the appropriate counter: `ENOENT` → `working.NotFound++`; any other I/O error → `working.Other++`. For **non-root** jobs: emit the final batch with `Continued: false`, `Entries: <unflushed tail only>`, `Errs: <working ErrCounts>`, `ErrUnreadable: false` (the directory was readable, the FS just blew up mid-read). `ENOENT` advances the reducer-side "disappeared" counter (visible under `--verbose`); other errors advance the "other errors" counter and surface in the footer per § 10. For **root** jobs (depth = 0): abort to the CLI, exit 1 (a vanished root cannot be partial-success).
6. **Then** (after the final batch has been delivered to the sink) for each entry in `pendingSubdirs`, `AddInFlight(1)` and `Push` a new `DirJob` carrying the **already-statted metadata** (path, dev, ino, blocks/size) **and the ancestor stack** (`append-copy(parent.Ancestors, parent.(Dev, Ino))`, where the copy is made so sibling pushes don't share backing storage). Pushes are non-blocking. The child worker uses the pre-statted metadata if its own `readdir` fails — so the row is preserved.

**`-L` cycle detection in the queue model.** We don't have actual recursion, so the "ancestor stack" travels in `DirJob.Ancestors` (§ 8). When `-L` is on and a symlink resolves to a directory target, the resolver checks the resolved `(dev, ino)` against **`Ancestors ∪ { (current job's Dev, Ino) }`** — including the current node catches self-loops like `/r/loop -> .`. A match means a cycle and the subtree is skipped (with a `--verbose` note). Ancestors are append-copied at push-time, so each `DirJob` carries an immutable snapshot of its own recursion path — no shared state, no locks.

**Directory-inode dedup (§ 3.6) lives in the reducer, not the walker.** The walker may walk the same directory inode via two different paths (overlapping operands; under `-L`, symlink-resolved aliases) and the reducer's `dirInodes` map deterministically picks one owner per inode in Phase B.1 (§ 6.5). Each walk produces its own `DirBatch`es and `DirNode`; correctness does not depend on the walker spotting the duplicate. The walker **does not** maintain a `visitedDirs` set — a walker-side skip would record only one sighting (the first walker's arrival), making the eventual owner depend on scheduling and breaking v3.3's lex-deterministic ownership guarantee. Re-walking the same dir-inode under `-L` is wasted I/O, accepted as the cost of determinism in v3.3; if Phase 2 benchmarks show the cost is painful, the optimization must register *both* sightings before skipping (so Phase B.1 still has a lex-tiebreakable set), not merely short-circuit.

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
// ReducerInput is the sealed type accepted by the reducer's sink channel.
// Both DirBatch (from the walker) and RootEntry (from the CLI for non-directory
// root operands) implement it (§ 6.3, § 6.5).
type ReducerInput interface { isReducerInput() }
func (DirBatch) isReducerInput()  {}
func (RootEntry) isReducerInput() {}

type Walker interface {
    // WalkRoot drains a single root into the sink. The caller owns the sink
    // channel and closes it after the LAST WalkRoot AND the last RootEntry
    // for this run have been sent. Returns when:
    //   - all jobs originating from this root have been processed and sent
    //     (clean completion), OR
    //   - ctx is cancelled (early return; batches in-flight to sink continue), OR
    //   - the root job's open or readdir failed (returns the wrapped fs error;
    //     CLI prints + exits 1 per § 3.5).
    // The walker only sends DirBatch values; ReducerInput is the channel type
    // because the CLI multiplexes RootEntry through the same channel.
    WalkRoot(ctx context.Context, opts WalkOptions, root RootSpec, sink chan<- ReducerInput) error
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

1. **Normalize:** the CLI captures **whether the raw operand has a POSIX directory-required suffix** — a trailing `/`, `/.`, or `/..` — into a per-operand `RequireDir` flag *before* normalization. (`du file/`, `du file/.`, and `du file/..` all fail `ENOTDIR` in POSIX; we honor the same.) Then the CLI folds the operand through `filepath.Abs` (which can return an error — fatal exit 1) then `filepath.Clean`. `Clean` resolves redundant separators, `.`/`..` segments, and strips trailing `/`; relative paths become absolute. Normalization is **lexical only** — we do **not** call `filepath.EvalSymlinks`.

   **Phase 1 POSIX deviations** (documented limitations versus `du`):
   - **`..` through symlinks.** `filepath.Clean` resolves `..` against the *lexical* parent (`a/symlink/..` cleans to `a` rather than to the symlink target's parent). Users wanting POSIX `..` traversal should provide canonical paths.
   - **`..` through non-existent or non-directory intermediate components.** `Clean` resolves `..` lexically without checking that each intermediate component exists and is a directory (`/etc/nonexistent/..` cleans to `/etc` and gets walked; `SPEC.md/..` cleans to `.` and gets walked; `file/../x` cleans to `x`; all three error in `du`). Phase 1 accepts this deviation rather than performing per-component `lstat` verification. Users should provide canonical paths; pathological POSIX-edge inputs may produce different output than `du`. Phase 2 may revisit if benchmarks/tests show it matters.
2. **Stat.** Determine which of `Lstat`/`Stat` to use, then enforce the directory-required rule:
   - **Stat selector:** under `-L` (Phase 2), use `Stat` (follow symlinks). Otherwise, if `RequireDir` is true *and* an initial `Lstat` reveals a symlink, fall through to a second `Stat` (so `dude /symlink-to-dir/` walks the target, matching `du`). Otherwise use `Lstat`.
   - **POSIX directory-required check.** Regardless of `-L`, if `RequireDir` is true and the **final** resolved kind is *not* `KindDir`, the CLI exits 1 with an `ENOTDIR`-equivalent error (`dude file/`, `dude file/.`, `dude file/..`, and `dude -L symlink-to-file/` all fail, matching `du`).
   - The result populates `RootSpec.{Kind, Dev, Ino, Blocks, Size}`. The walker's initial `DirJob` for this root carries `Ancestors = []` (the root has no ancestors on its own recursion path).
3. **Dispatch:** if `Kind == KindDir`, invoke `walker.WalkRoot(ctx, opts, RootSpec, sink)`. Otherwise (file, symlink-not-followed, special), the CLI sends a `RootEntry{Spec}` **on the same `sink` channel** used for `DirBatch`. The sink is typed as a sealed-interface channel — `chan reducerInput` where `reducerInput` is satisfied by both `DirBatch` and `RootEntry` (concretely either a type-tagged struct or a small wrapper) — so the reducer drains both via one `select`/`range` loop and Phase B waits on a single close. No walker is invoked for non-directory roots; the CLI sends the `RootEntry` synchronously (in command-line order) before moving to the next operand.
4. **Failure:** any stat error on a root operand is fatal: print the error and `os.Exit(1)`. Root-level errors are **not** sentinel-suppressed (§ 3.5).

Walker implementations:

- **`stdlib`** (`internal/walk/stdlib`, any OS, Phase 1): `(*os.File).ReadDir(batch)` + `os.Lstat`.
- **`linux`** (`internal/walk/linux`, `//go:build linux`, Phase 4): `unix.Getdents` directly into a reusable buffer; `unix.Statx` with `STATX_BASIC_STATS|STATX_BLOCKS` requesting only used fields. Phase 4 win comes from avoiding Go `DirEntry` allocation and minimizing the statx field mask, *not* from skipping statx.
- **`uring`** (`internal/walk/uring`, `//go:build linux && uring`, Phase 5): batched `statx` via `io_uring`.

### 6.4 Inode tracking

The reducer maintains **two** `map[DevIno]*...` structures — one for leaf inodes, one for directory inodes — both consulted in Phase B to pick a deterministic owner.

```go
// Leaf inodes: regular files, symlinks (no -L), and -L-resolved file/special targets.
type leafInodeRec struct {
    Bytes     int64         // accounted bytes (disk or apparent, per opts)
    Sightings []leafSighting
}
type leafSighting struct {
    Leaf    *LeafResult   // the leaf row that would own the bytes if attributed here (§ 6.5)
    RootIdx int           // tie-break for equal FullPaths from overlapping operands
}

// Directory inodes: every walked directory, regardless of -L.
type dirInodeRec struct {
    SelfBytes int64         // self-blocks of the dir inode (or 0 for apparent-size of a dir)
    Sightings []dirSighting
}
type dirSighting struct {
    Node    *DirNode     // the DirNode that would own SelfBytes if attributed here (§ 6.5)
    RootIdx int          // tie-break
}
```

`leafSighting.Leaf.FullPath` (resp. `dirSighting.Node.Path`) is the lexical key for Phase B's `argmin`; `RootIdx` breaks ties for overlapping operands where two roots produce identical normalized paths.

Memory cost: ~96 bytes/leaf-inode + ~32 bytes/sighting; ~80 bytes/dir-inode + ~24 bytes/sighting. For 1M unique files + 50k unique dirs with one sighting each, ~135 MB. We accept this as the cost of correct, deterministic dedup. (Optimization opportunity later: skip leaf tracking when `nlink == 1` AND `-L` off AND CLI-verified non-overlapping roots; skip dir tracking when no overlap and `-L` off. Out of scope for v3 unless benchmarks demand it.)

### 6.5 Reducer (two-phase, single owner)

A single goroutine consuming `DirBatch` values and `RootEntry` records.

**Phase A — streaming reduction (during walk):**

For each `DirBatch`:
1. Look up or create the `DirNode` keyed by `(RootIdx, DirPath)` in the reducer's `dirNodes map[dirKey]*DirNode`. On **creation**:
   - Set `SelfBytes = DirBytes`, leave `OwnBytes = 0` (Phase B will fill it in).
   - **Wire into the tree.** If `Depth == 0` this is a root; record it as one of the reducer's per-root entry points. If `Depth > 0`, look up the parent `DirNode` by `(RootIdx, filepath.Dir(DirPath))` — guaranteed to already exist by the emit-before-push invariant (§ 6.2) — and append `self` to `parent.Children`; set `self.Parent = parent`.
   - Append a `dirSighting{Node, RootIdx}` to `dirInodes[(DirDev, DirIno)].Sightings` (on first creation of this key, record `SelfBytes` on the rec — all walks of the same dir-inode observe identical self-bytes).
   - Subsequent batches for the same `(RootIdx, DirPath)` — i.e. `Continued` batches from a split big directory — attach to the existing node and do **not** re-register a sighting or re-wire to parent.
2. For each `Entry` (regardless of kind — file, symlink, special):
   - Create a `LeafResult` with `Parent = <the DirNode from step 1>` (Phase B.2 uses this back-pointer to update `OwnBytes`/`OwnFiles`), append it to `DirNode.Leaves`. Append a `leafSighting{Leaf, RootIdx}` to `leafInodes[(Entry.Dev, Entry.Ino)].Sightings`. Record `Bytes` on the rec on first sighting (all sightings of the same inode carry identical bytes, so order doesn't matter).
   - **Do not yet add `Entry.Bytes` to `DirNode.OwnBytes`** — Phase B does that after dedup is resolved.
3. Update enabled histograms' counts (byte-totals are reconciled in Phase B).
4. Update progress atomics.

For each `RootEntry` (file/symlink/special as a root operand): the reducer creates a synthetic root `DirNode` keyed `(RootIdx, RootSpec.Path)` with `SelfBytes = 0`, **does not register a dir-inode sighting** (the operand's inode is a leaf, not a directory — it lives in `leafInodes`), then constructs a single `LeafResult` with `Parent = <synthetic root DirNode>` and **`Bytes` resolved from `RootSpec` in the configured mode** — `RootSpec.Blocks` when `opts.ApparentSize == false`, and (per § 3.1) `RootSpec.Size` for regular files / symlinks-not-followed but **0** for specials (FIFO/socket/block/char) when `opts.ApparentSize == true`. The same value is also stored as the `Bytes` field on the `leafInodeRec` (first sighting wins, all sightings of the same inode agree by construction). The reducer then appends the `LeafResult` to that node's `Leaves` and records a leaf sighting.

```go
type DirNode struct {
    Path       string
    RootIdx    int     // identity is (RootIdx, Path) — overlapping roots get separate trees
    Parent     *DirNode
    SelfBytes  int64   // directory inode's own blocks (or 0 for file/symlink roots)
    OwnBytes   int64   // 0 during Phase A; Phase B.1 adds SelfBytes for the owner; Phase B.2 adds attributed leaf bytes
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

**Leaf retention.** Every entry produces a `LeafResult` in memory during the walk, double-referenced from both `leafInodes.Sightings` (Phase B uses it to update `Bytes`) and `DirNode.Leaves` (the renderer uses it for direct-child rows). After Phase B completes, the reducer (a) drops the entire `leafInodes` map — the dedup decisions are locked into each `Leaf.Bytes` and don't need to be reconsulted — and (b) prunes each `DirNode.Leaves` to keep only leaves the renderer will display: depth ≤ 1 for flat output (each root's direct children), depth ≤ `--depth` for `--tree`. After this drop+prune step, only in-window leaves remain reachable; out-of-window leaves become garbage. This does **not** lower peak memory (the peak is during Phase A/B, before any drop); it just shrinks the working set before Phase C and the renderer run.

**Phase B — deterministic attribution (after walk completes):**

When the sink channel closes and all records (both `DirBatch` and `RootEntry` — § 6.3 single-channel design) are drained, run two sub-passes. Both use the same lexical `argmin` discipline — paths first, `RootIdx` as the tie-break.

**Phase B.1 — directory self-bytes attribution:**

```
for each dirInodeRec D in dirInodes:
    if --count-links:
        // -l: every sighting gets full self-bytes (matches du -l, § 3.3).
        for each s in D.Sightings:
            s.Node.OwnBytes += D.SelfBytes
    else:
        // Default: lex-smallest (Path, RootIdx) owns; losers stay at 0.
        owner := argmin(D.Sightings, by (s.Node.Path, s.RootIdx))
        owner.Node.OwnBytes += D.SelfBytes
        // Losing sightings: their row renders with 0 self-bytes.
```

**Phase B.2 — leaf attribution:**

```
for each leafInodeRec R in leafInodes:
    if --count-links:
        // -l: every sighting fully accounted (matches du -l)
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

The shared tie-break `(path, RootIdx)` handles both in-tree aliases (hardlinks, `-L` symlink dir-aliases) and cross-root overlap (overlapping operands with identical normalized paths). Run-to-run output is bit-identical regardless of `DirBatch` arrival order, **including under `-L`** (§ 7.1).

**Worked example 1 — hardlink across visible rows (single root):**

```
Tree (root = /r):
  /r/a/f   ← hardlink to inode X (st_blocks*512 = 100)
  /r/b/f   ← hardlink to inode X
  /r/c/g   ← regular file, 50 bytes
(directory self-bytes omitted for brevity)

Phase A (any DirBatch order):
  leafInodes[X] = {Bytes: 100, Sightings: [
                     {Leaf: <leaf "/r/a/f">, RootIdx: 0},
                     {Leaf: <leaf "/r/b/f">, RootIdx: 0}]}
  leafInodes[Y] = {Bytes:  50, Sightings: [
                     {Leaf: <leaf "/r/c/g">, RootIdx: 0}]}

Phase B.2 (default):
  X → owner = argmin by (FullPath, RootIdx) = "/r/a/f"
       /r/a/f.Bytes = 100;  /r/a.OwnBytes += 100
       /r/b/f.Bytes =   0;  /r/b.OwnBytes += 0
  Y → /r/c/g.Bytes  = 50;  /r/c.OwnBytes += 50

Phase B.2 (-l):
  X → /r/a/f.Bytes = 100; /r/b/f.Bytes = 100
      /r/a.OwnBytes += 100;  /r/b.OwnBytes += 100

Phase C: post-order roll-up of /r/a, /r/b, /r/c into /r.
```

**Worked example 2 — overlapping file operand `dude . SPEC.md`** (run from `/home/sean/aix/dude`):

```
After CLI normalize + stat:
  Root 0:  /home/sean/aix/dude          (kind=dir)  → WalkRoot
  Root 1:  /home/sean/aix/dude/SPEC.md  (kind=file) → RootEntry

Phase A:
  Walk of root 0 produces a leaf for /home/sean/aix/dude/SPEC.md
  attached to root 0's DirNode for /home/sean/aix/dude.
  RootEntry for root 1 creates a synthetic root DirNode keyed
  (1, /home/sean/aix/dude/SPEC.md) with a single leaf at the same path.
  No dir-inode sighting for the SPEC.md root (it's a file).

  leafInodes[SPEC.md (dev,ino)] = {Bytes: N, Sightings: [
    {Leaf: <root-0 leaf, FullPath: ".../SPEC.md">, RootIdx: 0},
    {Leaf: <root-1 leaf, FullPath: ".../SPEC.md">, RootIdx: 1}]}

Phase B.2 (default):
  Same FullPath → tie-break by RootIdx → 0 < 1 → root 0 owns.
    root-0 leaf.Bytes = N;  parent.OwnBytes += N
    root-1 leaf.Bytes = 0;  parent.OwnBytes += 0

Output:
  Section for `. `      (root 0): SPEC.md row shows full N bytes
  Section for `SPEC.md` (root 1): the file row shows 0 bytes
                                  (already counted in root 0)
```

**Worked example 3 — overlapping directory operands `dude /r /r/sub`** (illustrates Phase B.1):

```
Tree:
  /r/sub/a   ← file, inode X (100 bytes)
  /r/sub/    ← directory, inode S (self-blocks = 4096)
  /r/        ← directory, inode T (self-blocks = 4096)

After CLI normalize + stat:
  Root 0:  /r       (kind=dir) → WalkRoot
  Root 1:  /r/sub   (kind=dir) → WalkRoot

Phase A (roots run sequentially, § 3.3):
  Root 0 walks /r and /r/sub:
    DirNode(0, /r);     dirInodes[T] += {Node: <0,/r>,     RootIdx: 0}
    DirNode(0, /r/sub); dirInodes[S] += {Node: <0,/r/sub>, RootIdx: 0}
    LeafResult /r/sub/a; leafInodes[X] += {Leaf, RootIdx: 0}
  Root 1 walks /r/sub:
    DirNode(1, /r/sub); dirInodes[S] += {Node: <1,/r/sub>, RootIdx: 1}
    LeafResult /r/sub/a; leafInodes[X] += {Leaf, RootIdx: 1}

  dirInodes[S].Sightings = [{<0,/r/sub>, 0}, {<1,/r/sub>, 1}]   ← same Path; RootIdx tiebreaks
  dirInodes[T].Sightings = [{<0,/r>, 0}]
  leafInodes[X].Sightings = [{<0 leaf>, 0}, {<1 leaf>, 1}]      ← same FullPath; RootIdx tiebreaks

Phase B.1:
  T → owner = <0,/r>:     OwnBytes += 4096
  S → owner = <0,/r/sub>: OwnBytes += 4096
        loser  = <1,/r/sub>: OwnBytes stays 0

Phase B.2:
  X → owner = <0 leaf>:   OwnBytes += 100 on <0,/r/sub>
        loser  = <1 leaf>:   <1,/r/sub>.OwnBytes += 0

Phase C:
  Root 0:  /r/sub.Bytes = 4096 + 100 = 4196
           /r.Bytes     = 4096 + 4196 = 8292
  Root 1:  /r/sub.Bytes = 0    + 0   = 0

Output:
  Section for /r      (root 0): /r/sub row shows 4196 bytes; total 8292
  Section for /r/sub  (root 1): /r/sub row shows 0 bytes
                                 (already attributed in root 0)
```

**Phase B on cancellation.** Under emit-then-push ordering (§ 6.2), a child's `DirBatch` never arrives before its parent's. On cancellation, some subtrees simply have no batches — those `DirNode`s never exist. Phase B and C then run over whatever was collected; partial output is internally consistent (deduped, rolled up) and the footer is marked `(interrupted)`.

**Phase C — rollup (after Phase B):**

Post-order traversal of the parent/child tree built in Phase A:

```
node.Bytes = node.OwnBytes + Σ child.Bytes
node.Files = node.OwnFiles + Σ child.Files
```

`--shallow` skips Phase C and renders `OwnBytes` / `OwnFiles` directly.

### 6.6 Histograms

All histograms live in the reducer struct. Each is updated in Phase A (for non-dedup'd entries) or Phase B (for dedup'd ones), so totals always reflect post-dedup state.

- `size`: array of `(count, bytes)` pairs over fixed buckets.
- `ext`: `map[string]*extStat` keyed by lowercased extension (capped at 8 chars; empty key for none). Extension is computed only when this histogram is enabled.
- `tree`: counts by depth (0..63, clamped) and by child-count bucket.

Disabling a histogram = the reducer skips that update; zero overhead.

### 6.7 Progress reporter

A `Progress` struct holds atomic counters. **Per-entry counters** (file count, byte total, error counts) are incremented as each `Entry` is seen, so big-directory batches reflect their progress incrementally even before the dir's final batch arrives. **Per-directory counters** (dir count, "currently walking" path) increment only on the **final** batch of each directory (`Continued: false`) so a 4096-entry split big-dir is still counted as one dir. A separate goroutine reads the atomics on a 100 ms ticker and emits a line via the Console Writer.

Library: `github.com/schollz/progressbar/v3`. Auto-suppressed when `!isatty(stderr)`, `--quiet`, or `--progress=never`. Also suppressed under `--verbose` (per-entry logs conflict with single-line redraws).

### 6.8 Output formatter

Owned by the renderer, invoked once after Phase C. Inputs: the reducer's per-root entry list — one entry per command-line operand, in CLI order. **For a directory root** the entry is the root `DirNode`, and the renderer descends into `Children`/`Leaves` to render the section. **For a non-directory root** (file, symlink-not-followed, special) the entry is still the synthetic root `DirNode` created in Phase A (§ 6.5), but its `Children` is empty and `Leaves` holds exactly one `LeafResult`; the renderer recognizes this shape and renders the section as a single `LeafResult` row (no enclosing directory header — the single row *is* the operand). Rows are always `DirNode` or `LeafResult` — never `Entry`, which is the walker's wire type, not a render type.

**Deterministic ordering.** Every sort the renderer performs uses a *primary key + path tiebreak* pair, so output is bit-stable across runs even when many rows share the same primary value. The renderer pulls a canonical `(path, rootIdx)` pair from each row regardless of its concrete type: a `DirNode` row uses `Node.Path` and `Node.RootIdx`; a `LeafResult` row uses `Leaf.FullPath` and `Leaf.Parent.RootIdx`.

| `--sort` | Primary | Tiebreaks |
| --- | --- | --- |
| `size` (default) | `Bytes` descending | `path` ascending (lex), then `rootIdx` ascending |
| `name` | `path` ascending (lex) | `rootIdx` ascending |
| `count` | `Files` descending | `path` ascending (lex), then `rootIdx` ascending |

`--reverse` flips the *primary* key only. Tiebreaks remain ascending so equal-primary rows still appear in a deterministic order — concretely: under `--sort=size --reverse`, `Bytes` becomes ascending while `path` and `rootIdx` tiebreaks stay ascending; under `--sort=name --reverse`, `path` becomes descending while `rootIdx` tiebreak stays ascending; under `--sort=count --reverse`, `Files` becomes ascending while `path`/`rootIdx` tiebreaks stay ascending. Children of a `DirNode` (used by `--tree`) and per-root sections at the top level use the same comparator. JSON `entries` order follows the rendered order so that `--json` and the text output agree.

- `internal/render/flat.go` — sorted, human-formatted rows, optional inline bars.
- `internal/render/tree.go` — indented hierarchy, depth-limited.
- `internal/render/json.go` — stable JSON schema (§ 9.4).
- `internal/render/histo.go` — histogram blocks below the main output.

### 6.9 Console Writer & permission-error sentinel (per-run state)

```go
// AIDEV-NOTE: Per-run state, not package-global. Multiple invocations within
// one process (tests, library use) each get a fresh ConsoleWriter.
type ConsoleWriter struct {
    mu       sync.Mutex
    out, err io.Writer
    isTTY    bool
    permOnce sync.Once    // gates the first-time sentinel message
}

func (c *ConsoleWriter) ReportPerm(path string) {
    c.permOnce.Do(func() {
        c.Errf("Unable to read %s, output will omit unreadable entries, use sudo for more complete output\n", path)
    })
    // No count kept here — count comes from the reducer's aggregated
    // ErrCounts.PermDenied (§ 8, § 6.5). Single source of truth.
}

func (c *ConsoleWriter) Errf(format string, args ...any) { /* mu-guarded; clears progress line first */ }
func (c *ConsoleWriter) SetProgress(line string)         { /* mu-guarded */ }
```

**Single source of truth for error counts.** The reducer accumulates `ErrCounts` (§ 8) from every incoming `DirBatch` into per-run totals (`PermDenied`, `NotFound`, `Other`). The renderer reads these totals for the footer (`· N unreadable · M disappeared · K other errors`) and for JSON `totals.{skipped_unreadable, other_errors}`. `ConsoleWriter.ReportPerm` only emits the first-occurrence message; it does **not** keep its own count. This avoids the v3.3-early-draft divergence where the sentinel count and the reducer's count could disagree (e.g. mid-readdir `EACCES` only updating one of the two).

`--verbose` bypasses the `permOnce` gate and logs every error through the same `ConsoleWriter` (mutex-guarded, no torn lines with progress).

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
- **Channel ownership:** the CLI owns and closes the `ReducerInput` sink (§ 6.2 closure). The coordinator owns and closes its job queue.
- **Memory model:**
  - Unbounded job queue: peak size ≈ pending-directory frontier. For a 50k-dir tree, ~50k×100B = 5MB.
  - Per-worker in-flight: one `DirBatch` per worker. Batches split at 4096 entries (§ 6.2), so a single batch is ≤ ~400 KB. The 1024-slot sink buffer holds up to ~400 MB worst-case if every slot is maximally full *and* the reducer is fully stalled; realistic steady state is far lower because the reducer is single-threaded and drains promptly.
  - Inode trackers (leafInodes + dirInodes): ~135 MB total for 1M files + 50k dirs with one sighting each (~96 + 32 bytes per leaf-inode/sighting pair, ~80 + 24 bytes per dir-inode/sighting pair); see § 6.4.
  - Total: low hundreds of MB for million-file trees. **Documented; not a target for further optimization unless benchmarks demand it.**

### 7.1 Determinism

Hardlink attribution is deterministic because Phase B (§ 6.5) compares `(FullPath, RootIdx)` in a single post-walk step. `DirBatch` arrival order during Phase A does not influence the final attribution — `leafInodeRec.Bytes` is set on first sighting, but all sightings of the same inode have identical accounting bytes (`st_blocks` or `st_size` of the same inode), so this is order-independent. Directory self-bytes are similarly deterministic via Phase B.1 against `dirInodes`.

The `RootIdx` tie-break disambiguates overlapping operands where two roots produce sightings with identical normalized paths (e.g. `dude . SPEC.md`). Without it, lexical comparison on equal strings has no answer.

Single-sighting leaves, directory self-bytes, and non-followed symlinks are order-independent by construction.

**Directory-alias determinism under `-L`.** Two paths to the same directory inode may both be walked (the walker has no authoritative dedup — see § 6.2). Each walk produces a `DirNode` with its own path; Phase B.1 then picks the owner by lexical `(Path, RootIdx)`. The losing alias renders with 0 self-bytes and 0 attributed leaves (its leaves all lose to the winner's identical-inode entries by their own lex tiebreak). **Which alias wins is purely a function of the filesystem state, not scheduling**, so the output is fully deterministic even under `-L`.

Output is bit-identical across runs given the same FS state and the same operand list, including all of: hardlinks, overlapping operands, and `-L` directory aliases.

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
    Bytes   int64     // accounted bytes in the configured mode (§ 3.1, set by walker per § 6.2 step 3):
                      //   regular file: st_blocks*512 (disk) | st_size  (apparent)
                      //   symlink:      st_blocks*512        | st_size of target path
                      //   special:      st_blocks*512        | 0
}

type DirBatch struct {
    DirPath       string
    DirDev        uint64
    DirIno        uint64    // for -L cycle detection
    DirBytes      int64     // self-bytes of the directory in the configured mode:
                            //   disk:     st_blocks*512 of the directory inode
                            //   apparent: 0   (matches `du --apparent-size`, § 3.1)
    Depth         int       // 0 = root
    RootIdx       int
    Entries       []Entry   // file/symlink/special children (NOT subdirs); ≤4096 per batch.
                            // For a Continued: true batch, this is one of the 4096-entry
                            // chunks. For a Continued: false batch, this is the unflushed
                            // tail (may be nil if the dir was empty, exact-4096, or readdir-
                            // failed mid-stream).
    SubdirCount   int       // total subdir count, set only on the Continued: false batch.
    Continued     bool      // true for non-final chunks of a split big dir (§ 6.2 step 4).
    Errs          ErrCounts // accumulated error counts for this batch's processing window
                            // (i.e. since the previous batch for this dir, or since open).
    ErrUnreadable bool      // EACCES/EPERM caused readdir to refuse this dir (§ 6.2 step 1
                            // for never-opened, step 5b for mid-stream). Does NOT mean the
                            // batch's Entries is empty — earlier Continued batches may
                            // have already flushed entries before the permission fault.
}

// ErrCounts is the typed error breakdown carried on every DirBatch (and rolled
// up by the reducer into the footer / JSON totals — see § 6.9, § 9.4, § 10).
type ErrCounts struct {
    PermDenied int  // EACCES / EPERM on open or metadata stat.
    NotFound   int  // ENOENT due to deletion race during walk (counted under --verbose
                    // as "disappeared").
    Other      int  // any other I/O error from open / readdir / lstat (surfaced as
                    // "· N other errors (use --verbose)" in the footer).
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

**Determinism: "stable subset" vs "volatile fields."** The accounting model is fully deterministic (§ 7.1), but two top-level fields necessarily vary between runs:

| Field | Volatile? | Why |
| --- | --- | --- |
| `started_at` | Yes | Wall-clock timestamp of the run |
| `elapsed_ms` | Yes | Wall-clock duration of the run |
| `schema`, `roots`, `totals`, `entries`, `histograms` | **No (stable subset)** | Pure functions of FS state + flags |

Run-to-run identity (§ 11.2 oracle, § 13 DoD) is asserted over the **stable subset**: tests serialize the JSON, delete `started_at` and `elapsed_ms`, and compare byte-for-byte. The full JSON, including timestamps, is what `dude --json` emits; tests just ignore the two volatile fields. There is intentionally **no** `--json-stable` flag — script consumers usually want the timestamps, and Phase 1 keeps the surface area minimal.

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
- Overlapping file operand (e.g., `dude . SPEC.md`).
- **Overlapping directory operands** (e.g., `dude /r /r/sub`) — Phase B.1 dir-inode dedup.
- Special files (FIFOs created at test setup).
- An unreadable directory (`chmod 0`, restored in `t.Cleanup`).
- A file-as-root operand.
- A symlink-as-root operand (both with and without `-L`).

### 11.2 Oracles

| Property | Oracle |
| --- | --- |
| Grand totals — non-overlapping operands, no hardlinks (disk) | `du -B1 <operands>` |
| Grand totals — non-overlapping, no hardlinks (apparent) | `du -b <operands>` |
| Grand totals — non-overlapping with hardlinks | `du -B1` / `du -b` (`du` dedups leaves the same way we do) |
| Grand totals — **overlapping** operands (default) | `Σ dude per-operand totals` equals `Σ du per-operand totals` (both tools dedup leaves and dirs; we differ only in attribution rule and 0-row rendering — § 3.3). Per-row attribution must be checked against the `internal/testfix` precomputed table. |
| Grand totals — **overlapping** operands with `-l` | `du -l <operands>` per operand (no dedup in either tool with `-l`). |
| Per-row equality — non-overlapping, no hardlinks | `du -B1` and `du -b` per operand |
| Per-row equality — hardlinks or overlap | `internal/testfix` precomputed table — `du` does not promise lexical attribution |
| Stable run-to-run | run `dude --json` ten times, **strip `started_at` and `elapsed_ms`** (§ 9.4 stable subset), expect bit-identical for the rest |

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
- Reducer with two-phase model (Phase A streaming, Phase B.1 dir attribution, Phase B.2 leaf attribution, Phase C rollup).
- File-as-root and symlink-as-root (no `-L`) operand support.
- Permission sentinel + per-run console writer.
- Flat formatter, sort by size desc, IEC + `--bytes`, `--top N`, `--apparent-size`.
- `--json` output (schema v1).
- `internal/testfix` fixture generator with per-row precomputation.
- **DoD:**
  - On every **non-overlapping** fixture: `dude --json --bytes` totals match `du -B1` (explicit operand list); `dude --json --bytes --apparent-size` totals match `du -b`.
  - On **overlapping**-operand fixtures (file-overlap `dude . F`; dir-overlap `dude /r /r/sub`): both `dude --json --bytes` and `dude --json --bytes --apparent-size` per-row bytes match the `testfix` precomputed oracle (which predicts both the `RootIdx`-tiebreak outcome and the dir-inode dedup in each mode). The **sum** of per-operand totals matches `du -B1` (resp. `du -b`) summed; presentation differs as documented in § 3.3.
  - Per-row equality with `du` on hardlink-free, non-overlapping fixtures.
  - Per-row equality with `testfix` precomputed oracle on hardlink fixtures.
  - **10×-rerun bit-identical output** on the stable subset (§ 9.4) for every fixture; tests strip `started_at` and `elapsed_ms` before comparing. Phase B is deterministic under both leaf and dir dedup (`-L` is Phase 2 — but its determinism contract is already proved out in § 7.1).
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
- **Inode-tracking optimization:** if benchmarks show the ~135 MB / (1M files + 50k dirs) cost (§ 6.4) is painful, add a fast path that skips leaf tracking when `nlink == 1` AND no `-L` AND CLI-verified non-overlapping roots, and skips dir tracking when no overlap AND no `-L`.
- **Snapshot/diff mode:** out of scope.
- **Windows support:** stdlib walker should build; `du`-compat undefined on NTFS. Deferred.
- **Bench-host CI:** running the perf suite needs a dedicated host. Manual until that exists.

## 16. Changelog

- **v3.3:** Address codex v3.2 review.
  - **Directory-inode dedup is reducer-owned and always on** (§ 3.6, § 6.4, § 6.5). Previously the visited-dirs set was per-coordinator and `-L`-only, which left overlapping operands like `dude /r /r/sub` double-accounting directory self-bytes and gave only a non-deterministic "first arrival" guarantee under `-L`. The reducer now maintains a `dirInodes` map alongside the existing `leafInodes` map; **Phase B.1** picks one dir owner per `(dev, ino)` by lex `(Path, RootIdx)` — symmetric to leaf attribution. This makes the whole output bit-deterministic, **including under `-L`** (§ 7.1).
  - **Compatibility framing corrected** (§ 1, § 3.3, § 11.2 oracle table). GNU `du` 9.10 *does* dedup directories across overlapping operands — the previous draft of v3.3 erroneously claimed it didn't. Both `du` and `dude` agree on the **sum** of per-operand totals; we differ in the attribution rule (`du` first-walked, `dude` lex-smallest) and in whether fully-overlapped operands render as 0-byte rows (`dude`) or are suppressed (`du`). `-l` disables cross-operand dedup in both tools.
  - **Phase B.1 honors `-l`** (§ 6.5). The first v3.3 draft made dir attribution unconditional; corrected so that `--count-links` gives every dir-inode sighting full `SelfBytes` (matching `du -l` against overlapping operands).
  - **JSON determinism scoped to a stable subset** (§ 9.4, § 11.2, § 13). The 10×-rerun bit-identity check excludes the volatile `started_at` and `elapsed_ms` fields — required because `--json` exposes timestamps for script consumers. Resolves the conflict with § 2's "modulo elapsed time" qualifier.
  - **Walker has no `visitedDirs` set** (§ 6.2). A walker-side skip under `-L` would make ownership depend on scheduling (only one sighting would reach Phase B.1), breaking v3.3's deterministic-ownership guarantee. Re-walking aliases is wasted I/O but accepted as the cost of determinism.
  - **Streaming `Continued` batches** (§ 6.2 steps 4–6). Workers no longer accumulate all chunks of a big directory before emitting; each 4096-entry chunk is sent to the sink as it's filled. Spreads backpressure across the directory and caps worker per-job memory at ~400 KB. Subdir `DirJob`s still push only after the final batch is delivered (emit-before-push invariant preserved).
  - **Renderer input typed as `LeafResult`** (§ 6.8). The earlier "either `DirNode` or `Entry`" wording leaked the walker's wire type into the renderer; `LeafResult` is the correct row type for file/symlink/special rows and file-as-root operands.
  - **Leaf-retention claim corrected** (§ 6.5). Dropping deep leaves after Phase B reduces post-walk working set before rendering; it does not lower peak memory (peak is during Phase A/B, before any drop).
  - **Progress counters split into per-entry and per-dir** (§ 6.7). Per-entry counters update as `Entry`s stream in (so big-dir progress is visible incrementally); per-dir counters only fire on `Continued: false`. Resolves the per-batch / per-dir wording inconsistency.
  - **Memory model updated** (§ 7) to call out both inode maps.
  - **Added Worked Example 3** (overlapping directory operands `dude /r /r/sub`) demonstrating Phase B.1; existing examples updated to reference `leafInodes`/`dirInodes`/`Phase B.1`/`Phase B.2` (§ 6.5).
  - **Phase 1 DoD updated** (§ 13) to split overlapping vs non-overlapping fixtures and to require bit-identical 10×-rerun for *every* fixture (Phase B is now deterministic for both leaf and dir dedup).
  - **Renderer sort tie-break specified** (§ 6.8). Every sort uses *primary key + path-then-RootIdx tiebreak*, so equal-size (or equal-name/count) rows are bit-stable across runs. Without this, the 10×-rerun DoD could fail purely on sort ambiguity.
  - **Phase A tree-wiring specified** (§ 6.5 step 1). The reducer keys `DirNode`s in a `dirNodes map[(RootIdx, DirPath)]` and wires child→parent links on first sighting of each batch. Previously the spec showed `DirNode.Children`/`DirNode.Parent` fields but never said when they were populated.
  - **Phase C also rolls up `Files`** (§ 6.5). Previously only `Bytes` was rolled up, leaving `--sort=count` and JSON `files` undefined for directory rows.
  - **Wire-level accounting in apparent mode pinned** (§ 6.2 step 3, § 8 type comments). The walker — not the reducer — owns the disk-vs-apparent decision. `DirBatch.DirBytes` and `Entry.Bytes` (and `RootEntry`'s synthesized leaf `Bytes`) all follow the § 3.1 mode table: specials and directory self-bytes are 0 in apparent mode; symlinks use target-path length.
  - **Non-directory root rendering specified** (§ 6.8). Each non-directory operand produces a synthetic root `DirNode` whose `Leaves` holds exactly one `LeafResult`; the renderer detects the shape and prints a single row (no enclosing directory header).
  - **Unified sink contract** (§ 6.2, § 6.3, § 7). Walker emits and CLI multiplexes `RootEntry` on the same `chan ReducerInput` (sealed union of `DirBatch` and `RootEntry`); Phase B awaits a single channel close. Previous spec required a separate channel that was never drained before Phase B.
  - **Root readdir failure is fatal at any depth** (§ 6.2 steps 1 and 5). Mid-stream `EACCES` on a root job now also aborts back to the CLI for an exit-1, matching § 10.
  - **POSIX trailing-slash semantics on operands** (§ 6.3 step 1/2). A `TrailingSlash` flag captures whether the raw operand ended with `/` before `filepath.Clean` strips it; if the path turns out to be a symlink-to-dir, the CLI follows the link to match `du`. `..` traversal through symlinks remains lexical and documented as a Phase 1 limitation.
  - **Final-batch emission unconditional on successful enumeration** (§ 6.2 step 5a). Every successfully-walked directory — including empty roots and the chunk after an exact-4096 split — emits a `Continued: false` batch, so the reducer reliably creates the root `DirNode`.
  - **Cancellation watcher reaped on clean walk** (§ 6.2 cancellation). `WalkRoot` derives `walkCtx` from the caller's `ctx` and `defer walkCancel()`s on return, so the ctx-watcher goroutine exits on either external cancellation or normal completion. Fixes a goroutine leak under long-lived contexts.
  - **POSIX `RequireDir` rule covers `/`, `/.`, `/..`** (§ 6.3 step 1/2). Per-component existence checks for `..` through non-existent paths remain a documented Phase 1 deviation (`filepath.Clean` resolves lexically). Pathological POSIX-edge inputs may differ from `du`; canonical paths always agree.
  - **Typed error counts** (§ 8 `ErrCounts`). `DirBatch.ErrSkipped` was a generic counter; replaced with `Errs ErrCounts{PermDenied, NotFound, Other}` so the reducer can drive the per-class footer ("47 unreadable", "3 disappeared", "N other errors") and the JSON `totals.{skipped_unreadable, other_errors}` keys without losing classification.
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
