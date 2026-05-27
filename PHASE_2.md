# Phase 2 — Ergonomics & du-flag parity

> **Purpose:** Phase 1 shipped a correct, deterministic `dude` with the minimum-viable flag surface. Phase 2 fills in the user-facing ergonomics: the symlink/filesystem flags from `du` (`-L`, `-l`, `-x`), display affordances (`--si`, `--sort`, `--reverse`, `--color`, `--shallow`), `--exclude` globs, and the progress UI (`--quiet` / `--progress`). The Phase-1-deferred testfix fixtures (most of which exercise symlinks / FIFOs / unreadable subtrees) also land here because Phase 2 is what makes them meaningful.
> **Reference:** [SPEC.md § 13](./SPEC.md) Phase 2 row. Implementation contracts: § 3.6 (`-L` / `-x`), § 6.2 step 3 (`-L` cycle), § 6.5 (`-l` Phase B short-circuit, `--shallow` C-skip), § 6.7 (progress), § 6.8 (sort table, `--shallow` rendering), § 6.9 (ConsoleWriter + progress redraw), § 8 (`WalkOptions.FollowSymlinks` / `OneFS` / `Exclude`).
> **Definition of Done:** see § 6 below.

---

## 1. Scope

In scope (Phase 2 must ship all of these):

- **`-l` / `--count-links`** — CLI flag + reducer wiring. Phase 1 already implemented the `Phase B.1` / `Phase B.2` short-circuits inside `internal/reduce`; Phase 2 just exposes the flag in `cmd/dude/main.go` and adds end-to-end tests with `du -l` parity on overlapping fixtures.
- **`-L` / `--dereference`** — Substantial walker change (SPEC § 3.6 / § 6.2 step 3). Symlinks become transparent: a symlink-to-file is accounted as its target inode (and the target's `(dev, ino)` enters the leaf dedup map); a symlink-to-dir is *walked* (a new `DirJob` for the resolved directory). Cycle detection uses `DirJob.Ancestors ∪ {(job.Dev, job.Ino)}` per § 6.2; cycles are **silently skipped** (`--verbose` log only — no error counter bump, per SPEC § 10). **Broken symlinks during walk emit a user-visible error via `ConsoleWriter.Errf` (always-on stderr, NOT verbose-gated; matches `du -L`'s `cannot access X: No such file or directory`) and bump `Other++` per SPEC § 6.2 step 3.** Target-stat `EACCES`/`EPERM` routes through the permission sentinel + bumps `PermDenied++` (per § 6.2 step 3); other target-stat I/O errors bump `Other++` and surface in the footer (`--verbose` shows the path). A broken `-L` symlink given as a root operand exits 1 (root-stat failure). **Under `-L -x`, after target resolution the walker re-applies `-x` against the resolved `(dev)` before pushing** — otherwise symlinks would bypass the filesystem-boundary check (§ 4.2.3 step 6.2).
- **`-x` / `--one-file-system`** — Walker-only change (SPEC § 3.6 last bullet). Per-root `st_dev` is captured at root-stat time and carried in `RootSpec`; during enumeration, any *directory* entry whose `st_dev` differs from its root's is **silently** skipped (no `DirJob` pushed, no error counter bump, no verbose log — per SPEC § 10 "directory cross-device entries are silently skipped"). Non-directory entries with a different `st_dev` are still accounted.
- **`--exclude PATTERN`** — Repeatable glob flag (SPEC § 5 / § 14 — `github.com/bmatcuk/doublestar/v4` for `**` support). Patterns match against each entry's basename **and** its full normalized path within the walked tree; if any pattern matches, the entry is skipped (directories aren't enumerated further; non-directory entries are dropped before `Lstat` accounting). Root-operand exclusion is silently ignored (`du` semantics) — `--exclude` filters descendants, not the operand itself.
- **`--shallow`** — Reducer + renderer. Phase 1 wired `ReducerOptions.Shallow` to skip Phase C rollup. Phase 2 finalizes the path:
  1. Phase C becomes a no-op (so `Node.Bytes`/`Files` stay at `0` after Phase B for non-leaf nodes).
  2. A final reducer pass copies `OwnBytes → Bytes` and `OwnFiles → Files` per node, so the renderer reads `Bytes`/`Files` unchanged (no branch).
  3. `Totals.Bytes = Σ root.OwnBytes` and `Totals.Files = Σ root.OwnFiles` (sum across operand roots only — under shallow, deeper nodes' Own values are NOT rolled up into the root, so the footer reflects "what the user sees in rendered rows summed across operand sections").
  4. **No `du` parity claim under shallow** — GNU `du` has no `--shallow` flag, only `-s` (summary, full rollup) and `--max-depth=N` (depth-bounded rollup); neither matches. Test coverage is via the oracle, which mirrors the steps above.
- **`--si`** — `internal/units` formatter extension (SI 1000-based ladder: `B`, `kB`, `MB`, `GB`, `TB`, `PB`, `EB`). Phase 1's `Format` becomes IEC-specific; a new `FormatSI` lives alongside it. The renderer picks based on mode.
- **`--sort size|name|count`, `-r` / `--reverse`** — Pure CLI plumbing. Phase 1's `internal/render/sort.go` already implements all three keys (with `--reverse` flipping the primary only, tiebreaks remain ascending per § 6.8). Phase 2 exposes the flags and passes `SortOpts{Key, Reverse}` into `LessFn`.
- **`--color=auto|always|never`** — Renderer ANSI for the SIZE column only (cyan when nonzero, default-color zero). `auto` follows `stdoutIsTTY` (captured by the CLI via `(*os.File).Stat()` + `mode & os.ModeCharDevice`; stdlib only). Hand-rolled ANSI; no new dependency. **Explicit deviation from SPEC § 13's piped-output-stable wording: `--color=always` deliberately forces ANSI into a pipe** (matches GNU `ls --color=always`). Scripts wanting clean text use `--color=never` or omit the flag (defaults to `auto`, suppressed in pipe). PHASE_2 documents this as a knowing exception to SPEC § 13's "piped output stable (no ANSI / no progress)"; the deviation is bounded to explicit user opt-in.
- **Progress UI** — `internal/progress` package, `github.com/schollz/progressbar/v3`. Atomic counters incremented from the reducer's Phase A:
  - **Per-entry counters**: `files`, `bytes`, `errPermDenied`, `errNotFound`, `errOther`. Updated as each `Entry` streams in (incremental visibility for big-dir batches).
  - **Per-dir counters**: `dirs`, `currentPath`. Updated on `Continued: false` batches only (a 4096-split big dir is one dir).
  A goroutine reads atomics on a 100 ms ticker; output goes through `ConsoleWriter.SetProgress` so progress and error lines don't collide. **Suppression precedence (matches SPEC § 6.7):** `--quiet` and `--verbose` ALWAYS suppress, regardless of `--progress`. After that, `--progress=never` suppresses; `--progress=auto` suppresses when `!isatty(stderr)`; `--progress=always` emits regardless of TTY status (a pipe consumer receives the escape bytes — a deliberate "user explicitly asked" override).
- **Phase-1-deferred testfix fixtures (7 of them)** — `NewBigDirSplit`, `NewUnreadableSubdir`, `NewSymlinkAsOperand`, `NewSymlinkToDirTrailingSlash`, `NewInTreeSymlinkNoFollow`, `NewBrokenSymlinkInTree`, `NewFifoSpecial`. The `Oracle.Predict` must handle each. Each test asserts in both `-L` and no-`-L` mode where relevant.
- **End-to-end test coverage:** `du`-parity for `-l`, `-L`, `-x` on non-overlapping fixtures; oracle round-trip for every new flag × every fixture; 10×-rerun bit-identity extended to the new flag matrix.

Out of scope (Phase 3 or later):

- `--tree`, `--depth N`, `--bars`, `--histo=size|ext|tree|all` — **Phase 3**.
- Linux fast path (`internal/walk/linux`), `--walker=auto|linux|stdlib` — **Phase 4**.
- io_uring — **Phase 5**.
- Per-component `..` existence verification (SPEC § 6.3 Phase 1 deviation; remains deferred — `filepath.Clean` is still lexical).
- Bench harness, throughput benchmarks against `du`.
- Color theming beyond the size column. Per-row color, syntax-highlighted paths, etc. are non-goals.
- `--exclude-from FILE` (gitignore-style pattern file). Stays explicit `--exclude PATTERN` repeatable.
- Windows: `-L` and `-x` semantics are POSIX-flavored; Windows builds still pass `go build` but are not test-covered.
- Restoring `cw *console.Writer` as an argument to `reduce.New` (Phase 1 deviation from PHASE_1.md § 4.5). The reducer remains silent; progress + verbose paths flow through the walker (`SetVerboseLogger`) and the CLI directly. Phase 2 will revisit if a real reducer-side diagnostic emerges (none expected — `-L` cycle / broken-symlink messages are walker-emitted).
- Restoring `-h, --human` shorthand binding (SPEC § 5). Phase 1's `-h ↔ --help` carry-forward is preserved in Phase 2 — see § 4.10 step 9 for the rationale (cobra-auto-help is the universal convention; `--human` is the default mode so users rarely need to ask for it explicitly). Decision deferred to Phase 3+ or until user feedback complains.

This file stays in-tree permanently as a historical record of the Phase 2 plan.

---

## 2. Repo bootstrap

`/home/sean/aix/dude` is on `master` with Phase 1's final commit (`69eb981` "Phase 1 M9: CHANGELOG + error-printing fixes"). Phase 2 work may happen on `master` (small commits) or on a feature branch — operator's call.

Verify before starting:
```sh
cd /home/sean/aix/dude
git status                  # clean working tree
git log --oneline -3        # expect: Phase 1 M9 + fixup + M8/M9 history
go build ./...              # green
make build fmt-check tidy-check vet test race lint   # green
./dude --version            # works
./dude /tmp                 # produces real output
```

Each milestone (§ 5) should be one commit; `make build fmt-check tidy-check vet test race lint` must pass at every milestone boundary.

New dependencies (`go get` at the top of M4 for exclude, M10 for progress; tidy after each):
```
github.com/bmatcuk/doublestar/v4   # M4 (--exclude)
github.com/schollz/progressbar/v3  # M10 (progress UI)
```

Both are MIT-licensed and listed in SPEC § 14. The license-SHA256 file (`LICENSE.sha256`) doesn't need to track these (it covers the repo's own LICENSE).

---

## 3. Directory layout (additions / changes)

```
.
├── PHASE_2.md                  ← this file (new)
├── CHANGELOG.md                ← updated in M11
└── internal/
    ├── progress/
    │   ├── doc.go              ← Phase 0 stub; replaced in M10
    │   ├── progress.go         ← new — Progress struct + atomics + ticker loop
    │   └── progress_test.go    ← new
    ├── walk/
    │   └── stdlib/
    │       ├── exclude.go      ← new — compiled-glob matcher
    │       ├── exclude_test.go ← new
    │       ├── walker.go       ← extended for -L, -x, --exclude
    │       └── walker_test.go  ← extended (per-flag tests)
    ├── reduce/
    │   ├── reducer.go          ← extended: Progress hook, Shallow path
    │   └── reducer_test.go     ← extended: shallow + -l end-to-end via fixtures
    ├── render/
    │   ├── color.go            ← new — ANSI helpers + auto-detection
    │   ├── flat.go             ← extended: --color, --shallow read OwnBytes
    │   ├── flat_test.go        ← extended
    │   ├── json.go             ← extended: --shallow JSON consistency
    │   ├── sort.go             ← extended: accept SortOpts from CLI (already supports all 3 keys)
    │   └── sort_test.go        ← extended
    ├── units/
    │   ├── units.go            ← extended with FormatSI
    │   └── units_test.go       ← extended
    └── testfix/
        ├── fixture.go          ← 7 new fixture constructors + oracle updates for -L mode
        ├── fixture_test.go     ← extended per-fixture coverage
        └── test_helpers_linux.go  ← extended if needed for symlink helpers
└── cmd/dude/
    ├── main.go                 ← new flags wired
    ├── main_test.go            ← extended (per-flag parse tests)
    └── e2e_test.go             ← extended (flag matrix; du-parity for -L/-l/-x)
```

Phase 1's `internal/errs/` and `internal/histo/` remain `doc.go` stubs. `internal/histo/` lights up in Phase 3.

---

## 4. File-by-file

This section gives the **intent and contract** for each Phase 2 file change. The full implementation derives from SPEC.md.

### 4.1 `internal/model/types.go`

Extensions only; existing types unchanged.

```go
// WalkOptions (existing) — fields already present, but Phase 1 didn't read them.
// Phase 2 wires:
//   FollowSymlinks bool      // -L  (already declared in Phase 1)
//   OneFS          bool      // -x  (already declared in Phase 1)
//   Exclude        []Glob    // --exclude (already declared in Phase 1)
//
// New: ExcludeMatcher (compiled, opaque) so the walker doesn't recompile globs
// per-job. The CLI compiles the patterns once and hands the walker an
// already-built matcher.
type ExcludeMatcher interface {
    Match(path, basename string) bool   // path is relative to the operand root
}

// (Glob type stays as documentation; compilation lives in internal/walk/stdlib/exclude.go.)
```

**`RootSpec` gets one new field, populated by the CLI's pre-stat:**

```go
type RootSpec struct {
    // ... existing fields ...
    Dev uint64   // already present
    Ino uint64   // already present
    // No new fields needed — Dev is already there for the -x comparison.
}
```

`AIDEV-NOTE:` on `WalkOptions.FollowSymlinks` / `OneFS` clarifying that Phase 1 declared but did not honor them; Phase 2 must wire each through the walker's per-entry path.

### 4.2 `internal/walk/stdlib/walker.go`

Three new code paths plus per-entry filter hooks. All changes layer on top of Phase 1's `processJob` without restructuring the existing step 1–6 flow.

#### 4.2.1 `--exclude` (M4)

A new helper `shouldExclude(opts, dirRelPath, entryName) bool` invoked **after `classifyKind` but before adding the entry to the batch or `pendingSubdirs`**. Match against:
- the entry's **basename** (`entryName`) with each `--exclude` pattern via `doublestar.PathMatch`, and
- the entry's **relative path** from the root (`filepath.Join(dirRelPath, entryName)`) with the same patterns.

If either match returns true, the entry is dropped — for non-directories, simply skipped; for directories, the subdir is not pushed (so its subtree is silently absent from output, matching `du --exclude`).

The dir-rel-path is tracked per-job: each `DirJob` gains a `RelPath` field. The root job has `RelPath = ""`. When `pushSubdirs` enqueues a child for a subdir entry whose discovered basename is `childName`, it sets the child's `RelPath = filepath.Join(parent.RelPath, childName)`. (`DirJob` has no `Name` field; the basename is in scope at the push site from the directory enumeration.)

`AIDEV-NOTE:` on the `RelPath` vs `Path` distinction: `Path` is the absolute filesystem path used for filesystem syscalls; `RelPath` is the user-readable, root-relative form used solely for matching. RelPath is also propagated into `DirBatch` (new `RelPath` field on the batch) so the test seam can verify exclude behavior without re-resolving paths.

#### 4.2.2 `-x` / `--one-file-system` (M5)

The walker captures the root's `st_dev` from `RootSpec.Dev` at the top of `WalkRoot` and stores it on the `Walker`-local state for the duration of that root's walk (one walker instance per `WalkRoot` call is sufficient — no goroutine-shared mutation).

Per § 3.6: only **directory** entries with `st_dev != rootDev` are skipped. Non-directory cross-fs entries are still accounted. The check happens after `Lstat` (we need `st_dev`). Skipped entries are **silently dropped** — no error counter, no verbose log (SPEC § 10 "directory cross-device entries are silently skipped"; `--verbose` is reserved for errors, and `-x` skips are policy-driven, not errors).

`AIDEV-NOTE:` on the per-root nature of the `-x` check: a multi-operand run computes the comparison independently per root, so `dude -x /home /var` doesn't accidentally treat `/home` and `/var` as "same" if they happen to share a `st_dev`.

#### 4.2.3 `-L` / `--dereference` (M7)

One milestone, no split — the leaf and dir-target paths land together so every milestone boundary leaves a buildable, runnable binary with `-L` either fully off or fully on. The CLI flag is wired at the end of M7.

**Per-entry symlink handling.** When `FollowSymlinks && entry.Mode&os.ModeSymlink != 0`:
1. `os.Stat(absPath)` to resolve the target. (Default uses `Lstat`.) The Stat call goes through the test seam (§ 4.3 fsiface.go extension).
2. **Broken target** (`Stat` returns `ENOENT`): unconditionally emit `cannot access <path>: No such file or directory` via `ConsoleWriter.Errf` (always-on stderr, NOT verbose-gated — matches `du -L` per SPEC § 6.2 step 3, SPEC § 3.6, SPEC § 10). Bump `Other++` in the running `ErrCounts`. Drop the entry. NOT a fatal error.
3. **Other stat error**, classified per SPEC § 6.2 step 3 / § 10:
   - **`EACCES` / `EPERM`**: route the path to the permission sentinel (`ConsoleWriter.ReportPerm` — first-occurrence message + `--verbose` per-path log); bump `PermDenied++` in the running `ErrCounts` (NOT `Other`). Drop the entry. The sentinel-vs-Errf split keeps `-L` target-EACCES indistinguishable from Phase 1's `Lstat` EACCES in the footer/JSON (single source of truth via `ErrCounts.PermDenied`).
   - **Other I/O error (`EIO`, etc.)**: bump `Other++`; `--verbose` logs the path; NO unconditional Errf (matches Phase 1's per-entry-other-error handling — footer surfaces the count; `--verbose` shows the path).
4. **Target is a regular file or special**: build the `Entry` from the target's stat info (`Dev`, `Ino`, `Bytes`) but keep the symlink path as the user-visible name (`FullPath = filepath.Join(job.Path, entryName)`). The leaf-inode dedup map (`leafInodes`) sees the target inode, so multiple symlinks to the same file dedup like hardlinks.
5. **Target is a symlink** (cannot happen — `Stat` followed it already): treat as the resolved kind from step 4 or 6.
6. **Target is a directory**: build the candidate `DirJob` with:
   - `Path`: the **symlink path** (`filepath.Join(job.Path, entryName)`), so output shows what the user typed.
   - `RelPath`: `filepath.Join(job.RelPath, entryName)`.
   - `Dev`, `Ino`, `Blocks`, `Size`: from the **resolved** stat.
   - `Ancestors`: `append-copy(job.Ancestors, job.(Dev, Ino))`.
   - `Depth`: `job.Depth + 1`.
   - `RootIdx`: same as `job`.
   Then run these checks **in order**, before pushing:
   1. **Cycle check** — compare resolved `(dev, ino)` against `job.Ancestors ∪ {(job.Dev, job.Ino)}` (current node included — catches self-loops like `/r/loop -> .`). On match: **silently** drop the symlink (matches SPEC § 6.2 cycle wording: "skipped (with a `--verbose` note)"); `--verbose` logs `skip <symlink-path>: directory cycle`; NO error counter bump.
   2. **Re-apply `-x`** — if `OneFS` is on and the **resolved** target's `dev != rootDev`, silently drop the symlink. This re-check is essential because the Lstat-stage `-x` test (§ 4.2.4 step 2) saw a symlink (not a directory) and didn't apply. SPEC § 3.6 / § 10 require `-x` to skip cross-fs *directories* — that semantic must be honored against the *resolved* target.
   3. **Push** the `DirJob` to the coordinator.
7. Re-entry into the same dir-inode via two different symlink paths is accepted by design — the reducer's `dirInodes` map deduplicates by `(dev, ino)` with lex `(Path, RootIdx)` tiebreak per § 6.5. SPEC § 6.2 v3.3: "walker has no `visitedDirs` set" — Phase B.1 owns the determinism guarantee.

`AIDEV-NOTE:` on the cycle check including the current node (catches `/r/loop -> .`); on the symlink-path-vs-resolved-stat duality in the pushed `DirJob`; on `leafInodes` deduplication catching symlink-to-file aliases; on the cycle vs broken-symlink classification asymmetry (cycle = silent + verbose-log; broken = unconditional Errf + `Other++`).

#### 4.2.4 Per-entry filter ordering

Aligns with SPEC § 6.2 step 3: "retrieve metadata via `Lstat` / `Statx`. Apply `-x` (dirs only), `--exclude`, `-L`."

1. **`Lstat`** the entry (always; produces `st_dev`, `st_ino`, `st_mode`, etc.). Metadata errors classify into the running `ErrCounts` per Phase 1 logic (no change).
2. **`-x` check** (§ 4.2.2). Directory entries with `st_dev != rootDev` are silently dropped.
3. **`--exclude` check** (§ 4.2.1). Entries matching any pattern are dropped (basename + relative-path test).
4. **`-L` resolution** (§ 4.2.3). If `FollowSymlinks` and entry is a symlink: `Stat` the target; classify per § 4.2.3 steps 2-7. The Stat call only happens for surviving symlinks — pre-filtered by `-x` and `--exclude` first. **A second `-x` check runs after `-L` resolves the target** (§ 4.2.3 step 6.2): the Lstat-stage `-x` test cannot reject a symlink (which has its own inode and `dev`); only the resolved-target `dev` reveals a filesystem boundary.
5. **Accounting**: build `Entry` from final stat info (`Lstat`'s for non-symlinks; `Stat`'s for `-L`-resolved symlinks); push to working batch or `pendingSubdirs`.

`AIDEV-NOTE:` on the ordering rationale — `-x` is cheapest (single field compare on the Lstat result); `--exclude` short-circuits before any `Stat` syscall (which `-L` may add); `-L` resolution is most expensive (extra syscall) and runs last only for entries that survive prior filters. **The `-x` recheck inside `-L` is mandatory** — without it, `dude -L -x /` would descend into `/proc` via a symlink even when `/proc` is on a different filesystem.

### 4.2.5 `internal/walk/stdlib/fsiface.go` (test seam extension)

Phase 1's `dirSource` exposes `OpenDir`, `ReadDir`, and `Lstat`. Phase 2's `-L` path needs `Stat` (follow-symlinks). Extension:

```go
type dirSource interface {
    OpenDir(path string) (dirHandle, error)
    Lstat(path string) (os.FileInfo, error)
    Stat(path string) (os.FileInfo, error)   // NEW — for -L target resolution
}
```

Production `osDirSource` delegates to `os.Stat`. Tests substitute a fake that returns canned `(os.FileInfo, error)` per path — used to inject broken-symlink (`ENOENT`), `EACCES`, and cycle conditions without needing real symlinks on disk.

`AIDEV-NOTE:` on `Lstat` vs `Stat` test injections being separate — a `-L` test fixture can return one value from `Lstat` (the symlink itself) and another from `Stat` (the target), exactly mirroring the production filesystem-level API.

### 4.3 `internal/walk/stdlib/exclude.go`

```go
package stdlib

import "github.com/bmatcuk/doublestar/v4"

// CompiledExclude is a small wrapper that pre-validates each user pattern
// (via doublestar.ValidatePattern at compile time) and exposes Match for the
// walker. Compilation is one-shot in the CLI; matching is hot-path.
type CompiledExclude struct {
    patterns []string
}

func CompileExclude(patterns []string) (*CompiledExclude, error) {
    for _, p := range patterns {
        if !doublestar.ValidatePattern(p) {
            return nil, fmt.Errorf("invalid --exclude pattern: %q", p)
        }
    }
    return &CompiledExclude{patterns: patterns}, nil
}

// Match returns true if the entry's basename OR root-relative path matches
// any of the configured patterns. Both forms are tested so users can write
// either `*.log` (basename) or `var/**/*.log` (path-anchored).
func (c *CompiledExclude) Match(relPath, basename string) bool {
    if c == nil {
        return false
    }
    for _, p := range c.patterns {
        if matched, _ := doublestar.PathMatch(p, basename); matched {
            return true
        }
        if relPath != "" {
            if matched, _ := doublestar.PathMatch(p, relPath); matched {
                return true
            }
        }
    }
    return false
}
```

Tests cover: basename-only pattern (`*.tmp`), path-anchored (`build/**`), `**`-wildcard (`**/.git/**`), empty matcher (`nil`), repeated pattern (idempotent), bad pattern (compile error).

`AIDEV-NOTE:` on the dual basename-and-path test — `du --exclude=PATTERN` traditionally matches `fnmatch(PATTERN, basename)` only; `dude` is **more permissive** by also testing the relative path. Documented as a deliberate ergonomic choice; users who want strict basename semantics use a leading `**/` or just the bare pattern.

### 4.4 `internal/reduce/reducer.go`

Two changes:

#### 4.4.1 `--shallow` Phase C skip (M3)

Phase 1 already gated Phase C on `!opts.Shallow` (`reducer.go:147`). Phase 2 finalizes the path with three small changes:

1. **Phase C remains skipped** under `opts.Shallow` (no change from Phase 1).
2. **A final post-Phase-B pass** walks every `DirNode` and copies `OwnBytes → Bytes`, `OwnFiles → Files`. This keeps the flat/JSON renderers branch-free — both read `Node.Bytes` / `Node.Files` unconditionally. The JSON schema is unchanged (same keys, just different sourced value).
3. **Totals aggregation under Shallow** sums **only operand-root contributions**: `Totals.Bytes = Σ_{r ∈ roots} r.OwnBytes`, `Totals.Files = Σ r.OwnFiles`. Rationale: under shallow, deeper nodes' Own values are NOT rolled into their roots; the footer reflects "the sum of what the user sees as rendered direct-child rows under all operand sections", which equals each root's OwnBytes (the rows under each operand sum to that operand's OwnBytes by construction). This is the only sensible footer for shallow output. Non-shallow totals continue to sum `r.Bytes` (rolled-up).

`AIDEV-NOTE:` on the Shallow totals path being operand-root-only, NOT a tree-wide sum of every node's OwnBytes (which would double-count when both a parent's directory self-bytes and child's own bytes exist). Use exactly `Σ root.OwnBytes`.

#### 4.4.2 Progress hook (M9)

A new optional `*progress.Progress` is plumbed in via:

```go
type ReducerOptions struct {
    // ... existing fields ...
    Progress *progress.Progress  // nil when --progress=never / --quiet / --verbose
}
```

When non-nil, the reducer increments **per-entry counters** in `phaseA` as each entry is appended to a `DirNode.Leaves`:

```go
if r.opts.Progress != nil {
    r.opts.Progress.AddEntry(entry.Bytes)   // bytes + file count
}
```

Per-batch the reducer also forwards `ErrCounts` so the progress line tracks errors as they accumulate:

```go
if r.opts.Progress != nil && (batch.Errs.PermDenied|batch.Errs.NotFound|batch.Errs.Other) != 0 {
    r.opts.Progress.AddErrs(batch.Errs)     // perm/notfound/other
}
```

And **per-dir** on `Continued: false` batches:

```go
if r.opts.Progress != nil && !batch.Continued {
    r.opts.Progress.AddDir(batch.DirPath)   // dir count + currently-walking
}
```

The Progress struct holds atomics; the reducer's writes are non-blocking. SPEC § 6.7's three-counter split (per-entry / per-batch errors / per-dir) is preserved.

`AIDEV-NOTE:` on the triple-counter pattern — big-dir progress visible incrementally; dir count still right after 4096-splits; error counts surface immediately so the user sees `47 unreadable · 3 disappeared` accruing in real time.

### 4.5 `internal/progress/progress.go`

New package. Single struct, atomics-driven.

```go
package progress

import (
    "sync/atomic"
    "time"

    "github.com/schollz/progressbar/v3"
)

// Progress holds the atomic counters that the reducer increments. A separate
// ticker goroutine reads them and emits a single redrawn line via the
// ConsoleWriter (which gates against error/verbose output).
//
// AIDEV-NOTE: Per-run state, not package-global. The CLI owns its lifecycle.
type Progress struct {
    files          atomic.Int64
    bytes          atomic.Int64
    dirs           atomic.Int64
    errPermDenied  atomic.Int64
    errNotFound    atomic.Int64
    errOther       atomic.Int64
    currentPath    atomic.Pointer[string]   // last-walked dir path; nil-safe
    bar            *progressbar.ProgressBar // nil when suppressed; reads atomics
    cw             consoleWriter            // interface; cleared by Stop
    stop           chan struct{}            // closes on Stop()
    done           chan struct{}            // closed by the ticker goroutine
}

type consoleWriter interface {
    SetProgress(line string)             // §6.9 — mu-guarded redraw
    ClearProgress()                      // optional helper to wipe the line
}

func New(cw consoleWriter) *Progress {
    return &Progress{cw: cw, stop: make(chan struct{}), done: make(chan struct{})}
}

// AddEntry increments per-entry counters (bytes + file count). Called from the
// reducer's Phase A on every Entry. Non-blocking.
func (p *Progress) AddEntry(bytes int64) {
    p.bytes.Add(bytes)
    p.files.Add(1)
}

// AddDir bumps the dir counter and updates the "currently walking" pointer.
// Called from Phase A on every final batch (Continued: false). Non-blocking.
func (p *Progress) AddDir(path string) {
    p.dirs.Add(1)
    p.currentPath.Store(&path)
}

// AddErrs forwards per-batch error counts so the progress line surfaces
// errors as they accumulate. Called from Phase A on every batch with any
// nonzero counter. Non-blocking.
func (p *Progress) AddErrs(errs model.ErrCounts) {
    if errs.PermDenied != 0 { p.errPermDenied.Add(errs.PermDenied) }
    if errs.NotFound != 0   { p.errNotFound.Add(errs.NotFound) }
    if errs.Other != 0      { p.errOther.Add(errs.Other) }
}

// Start spawns the ticker goroutine. Call once; Stop reaps it.
func (p *Progress) Start() {
    go p.run()
}

// Stop signals the ticker to exit and waits for it (caller-side coordination
// so the CLI can be sure no progress line is emitted after the renderer
// starts writing). Idempotent.
func (p *Progress) Stop() {
    select {
    case <-p.stop:
        // already stopped
    default:
        close(p.stop)
    }
    <-p.done
}

func (p *Progress) run() {
    defer close(p.done)
    t := time.NewTicker(100 * time.Millisecond)
    defer t.Stop()
    for {
        select {
        case <-p.stop:
            // final clear so the renderer starts on a clean line
            p.cw.ClearProgress()
            return
        case <-t.C:
            p.render()
        }
    }
}

func (p *Progress) render() {
    files := p.files.Load()
    bytes := p.bytes.Load()
    dirs := p.dirs.Load()
    perm := p.errPermDenied.Load()
    miss := p.errNotFound.Load()
    other := p.errOther.Load()
    var pathStr string
    if ptr := p.currentPath.Load(); ptr != nil {
        pathStr = *ptr
    }
    // Base line: dirs · files · bytes · path.
    line := fmt.Sprintf("scanning: %d dirs · %d files · %s",
        dirs, files, units.Format(bytes, 0))
    // Error trio: appended ONLY when non-zero so the line stays uncluttered
    // on clean walks (SPEC § 6.7 requires error counters; doesn't require
    // always-visible zeros).
    if perm|miss|other != 0 {
        line += fmt.Sprintf(" · %d unreadable · %d disappeared · %d other",
            perm, miss, other)
    }
    line += " · " + pathStr
    p.cw.SetProgress(line)
}
```

Tests use a fake `consoleWriter` to capture lines; verify counters land in output; verify `Stop()` is idempotent and `Start()` after `Stop()` is **not** supported (single-use struct — caller `New`s a fresh one per invocation).

`AIDEV-NOTE:` on `Stop()` being a **hard synchronization barrier**: the CLI must call `Stop()` *explicitly* after the reducer returns and **before** invoking the renderer (a deferred `Stop()` is insufficient — it runs only at function return, after the renderer has already written to stdout). The defer is belt-and-suspenders for panic / early-error paths. See § 4.10 step 3 for the wiring.

### 4.6 `internal/console/console.go`

Extend the existing `Writer` with progress-line gating.

```go
type Writer struct {
    // ... existing fields ...
    forceProgress  bool      // set by CLI when --progress=always; bypasses isTTY gate
    progressActive bool      // guarded by mu
    progressLine   string    // last-set; for redraw after ClearProgress
}

// SetForceProgress is called by main during construction if
// --progress=always, so the gate below admits non-TTY stderr.
func (c *Writer) SetForceProgress(force bool) {
    c.mu.Lock()
    defer c.mu.Unlock()
    c.forceProgress = force
}

// SetProgress writes the progress line on stderr. mu-guarded so it cannot
// torn-line with Errf / ReportPerm / ReportVerbose. Uses ANSI \r + erase-line.
// No-op when neither isTTY nor forceProgress is set.
func (c *Writer) SetProgress(line string) {
    c.mu.Lock()
    defer c.mu.Unlock()
    if !c.isTTY && !c.forceProgress {
        return
    }
    _, _ = fmt.Fprintf(c.err, "\r\x1b[2K%s", line)
    c.progressLine = line
    c.progressActive = true
}

// ClearProgress wipes the current progress line. mu-guarded.
func (c *Writer) ClearProgress() {
    c.mu.Lock()
    defer c.mu.Unlock()
    if (!c.isTTY && !c.forceProgress) || !c.progressActive {
        return
    }
    _, _ = fmt.Fprint(c.err, "\r\x1b[2K")
    c.progressActive = false
}

// Errf / ReportPerm / ReportVerbose all clear the progress line before writing
// to stderr (and re-emit it afterward if progressActive was true). Existing
// methods are extended; the public signature is unchanged.
```

`AIDEV-NOTE:` on the `forceProgress` gate — set only by `--progress=always` (CLI plumbing). Pipe consumers will see literal `\r\x1b[2K…` bytes; this is the user's explicit request, matching GNU `ls --color=always`'s philosophy. Every stderr write transparently wipes-and-restores the progress line, preventing the classic "Permission denied: /var/cache" splatted across a redrawn `scanning: …` line.

### 4.7 `internal/units/units.go`

Extension. Phase 1's `Format` becomes the IEC variant; a new `FormatSI` parallels it.

```go
// FormatSI formats n as an SI-prefixed (1000-based) string: "12.3 MB", "1.0 kB".
// Note the lowercase "kB" (SI convention; IEC uses uppercase "KiB").
func FormatSI(n int64, width int) string

// Format formats n as an IEC-prefixed (1024-based) string: "12.3 MiB".
// Unchanged from Phase 1.
func Format(n int64, width int) string
```

The **flat renderer** chooses based on a passed-in mode token: `unitsIEC`, `unitsSI`, or `unitsBytes`. The mode lands as a parameter on `Flat`; the CLI sets it from `--si` + `--bytes`.

**The JSON renderer is unaffected by `--si` or `--human` / `--bytes`.** JSON's `bytes` / `own_bytes` / `totals.bytes` fields are always raw `int64` (machine consumers want exact integers; the schema v1 contract — SPEC § 9.4 — guarantees this). `--si` and `--bytes` are display-only flags that influence *text* output only. Tests must include a regression: `dude --json --si /tmp` produces byte-identical output to `dude --json /tmp` (apart from `started_at` / `elapsed_ms`).

`AIDEV-NOTE:` on SI vs IEC casing (`kB` vs `KiB`); test `1000 → "1.0 kB"`, `1024 → "1.0 KiB"`. Also: JSON path must NOT see the units mode at all — the parameter is omitted from `JSON()`.

### 4.8 `internal/render/sort.go`

Existing comparator covers all three keys per § 6.8; Phase 1 hardcoded `SortOpts.Key = "size"` and `SortOpts.Reverse = false`. Phase 2:

1. Add a small CLI→SortOpts constructor:
   ```go
   func ParseSortOpts(key string, reverse bool) (SortOpts, error)
   ```
   Validates `key ∈ {"size","name","count"}`; errors otherwise.

2. The CLI passes `SortOpts` into `LessFn`; the renderer uses it for direct-child sorting and (in Phase 3) tree-children sorting.

No comparator logic changes — Phase 1's tests already cover all three key paths.

`AIDEV-NOTE:` on `--reverse` flipping only the primary, tiebreaks staying ascending — required for 10×-rerun bit-identity to survive `--reverse` (per § 6.8 v3.3 sort-tie clarification).

### 4.9 `internal/render/color.go`

New file. Minimal ANSI: cyan size, default zero.

```go
package render

import "io"

// ColorMode controls SIZE-column ANSI coloring.
type ColorMode int

const (
    ColorAuto ColorMode = iota   // honor isTTY
    ColorAlways                  // force on
    ColorNever                   // force off
)

// ParseColorMode parses --color=auto|always|never; returns an error on
// anything else (no implicit `--color` flag without a value — cobra wires
// only the long form with required argument).
func ParseColorMode(s string) (ColorMode, error)

// shouldColor returns true if rendering should emit ANSI codes given the
// mode and whether stdout is a TTY (detected by the CLI and passed in).
func (m ColorMode) shouldColor(isTTY bool) bool {
    switch m {
    case ColorAlways: return true
    case ColorNever:  return false
    default:          return isTTY
    }
}

// colorize wraps s in ANSI color escapes if enabled and n != 0; zero-byte
// rows render with default color so they're visually deemphasized.
func colorize(enabled bool, n int64, s string) string
```

Renderer changes (in `flat.go`):
- Take `colorMode ColorMode`, `stdoutIsTTY bool`, and `unitsMode UnitsMode` parameters on `Flat()`.
- For each row: **first** format the size string via the units dispatcher (`unitsMode.Format(row.Bytes, w)` — selects IEC / SI / raw bytes), **then** wrap the already-formatted string with `colorize(enabled, row.Bytes, formattedSize)`. Order matters: color must wrap whatever the units mode produced, otherwise `--si` / `--bytes` would silently regress to IEC under color.
- JSON output is **never** colored regardless of `--color` (machine consumers).

`AIDEV-NOTE:` on the explicit `--color=always` forcing-into-pipe behavior, matching `ls --color=always` (which also emits ANSI into a pipe). This is an explicit Phase 2 deviation from SPEC § 13's "piped output stable (no ANSI / no progress)" boilerplate — the deviation is bounded to explicit user opt-in via `always`, so default + `auto` behavior still matches SPEC § 13. Documented in CHANGELOG.

### 4.10 `cmd/dude/main.go`

Add the Phase 2 flags. Each is a one-liner on `rootCmd.Flags()`:

```go
rootCmd.Flags().BoolVarP(&rootOpts.countLinks, "count-links", "l", false, "Count each hardlink (no dedup)")
rootCmd.Flags().BoolVarP(&rootOpts.followSymlinks, "dereference", "L", false, "Follow symlinks")
rootCmd.Flags().BoolVarP(&rootOpts.oneFS, "one-file-system", "x", false, "Skip subdirs on different filesystems")
rootCmd.Flags().StringArrayVar(&rootOpts.exclude, "exclude", nil, "Glob pattern; repeatable")
rootCmd.Flags().BoolVar(&rootOpts.shallow, "shallow", false, "Don't roll up subdirectories")
rootCmd.Flags().BoolVar(&rootOpts.si, "si", false, "Use SI (1000) instead of IEC (1024)")
rootCmd.Flags().StringVar(&rootOpts.sortKey, "sort", "size", "Sort key: size|name|count")
rootCmd.Flags().BoolVarP(&rootOpts.reverse, "reverse", "r", false, "Reverse primary sort order")
rootCmd.Flags().StringVar(&rootOpts.color, "color", "auto", "Color mode: auto|always|never")
rootCmd.Flags().BoolVarP(&rootOpts.quiet, "quiet", "q", false, "Suppress progress UI")
rootCmd.Flags().StringVar(&rootOpts.progress, "progress", "auto", "Progress mode: auto|always|never")
```

Wiring in `runDude`:

1. Validate flags: `--sort` value in {size,name,count}; `--color` value in {auto,always,never}; `--progress` value in {auto,always,never}; `--exclude` patterns each `doublestar.ValidatePattern` clean. Bad value → error message + exit 1.
2. Compile excludes via `stdlib.CompileExclude(opts.exclude)`; pass into `WalkOptions.Excludes` (rename `Exclude []Glob` to `Excludes ExcludeMatcher` if needed, or keep the slice and have the walker hold the matcher separately — implementation choice; tests don't care).
3. **Progress instantiation precedence** (matches SPEC § 6.7):
   - `--quiet || --verbose`: progress = nil. (Always suppressed.)
   - `--progress=never`: progress = nil.
   - `--progress=always`: progress = New(cw); `cw.SetForceProgress(true)`. (Emits regardless of TTY.)
   - `--progress=auto` (default): if `stderrIsTTY`, progress = New(cw); else nil.
   Pass the result into `ReducerOptions.Progress`.

   **Lifecycle ordering** (critical — the ticker MUST stop before the renderer writes):
   ```go
   if progress != nil {
       progress.Start()
       defer progress.Stop()   // belt-and-suspenders for early-error paths
   }
   // ... walker loop + sink close + reducer.Run ...
   result := <-reducerDone
   if progress != nil {
       progress.Stop()           // EXPLICIT pre-render barrier; blocks until ticker exits
   }
   // ... render result ...
   ```
   Without the explicit `Stop()` call before rendering, the deferred `Stop()` runs only at function return — after the renderer has already written to stdout — and a final ticker fire could splat a `\r\x1b[2K…` over the rendered table. The explicit call is the documented synchronization barrier (§ 4.5 `AIDEV-NOTE:` on `Stop()` waiting before rendering); the `defer` only covers panic and early-error paths.
4. Parse `--color` into `ColorMode`. Detect `stdoutIsTTY` using **stdlib only**: `info, err := os.Stdout.Stat(); isTTY := err == nil && (info.Mode() & os.ModeCharDevice) != 0`. Same approach for `stderrIsTTY` against `os.Stderr`. Pass `colorMode` and `stdoutIsTTY` into the flat renderer. No new dependency (`golang.org/x/term`, `mattn/go-isatty`, etc.) required.
5. Wire `--count-links` → `ReducerOptions.CountLinks`. (No CLI-side normalization needed; Phase 1's reducer already short-circuits on it.)
6. Wire `--shallow` → `ReducerOptions.Shallow`.
7. Wire `--si` → renderer mode token.
8. Wire `--sort` + `--reverse` → `SortOpts` passed into renderer.
9. **`-L` operand-time symlink resolution:** at the pre-stat step (existing `prepareOperand`), under `-L`, use `os.Stat` (follow) instead of `os.Lstat`. A symlink-as-operand thus becomes its target. Per § 6.3 step 4, broken `-L` root symlink is a fatal exit-1 (no change from Phase 1's existing ENOENT handling).

**Phase 1 `-h` deviation forwarded.** SPEC § 5 lists `-h, --human` as the IEC-units shorthand; Phase 1 left `-h` bound to cobra's default `--help` (PHASE_1.md § 4.12 deviation rationale: rebinding cobra's auto-help is brittle, `--human` is the default mode so users rarely need to ask for it, `-h → --help` matches universal CLI convention). Phase 2 continues this deviation — `--human` remains long-only — for the same reason. Decision deferred to Phase 3+ or until user feedback says it matters. CHANGELOG records the carry-forward.

`AIDEV-NOTE:` in `runDude` on the order of progress Start/Stop bracketing the walker loop, with `defer progress.Stop()` covering early-exit paths. Without the defer, an unexpected error after `Start()` would leave the goroutine running until process exit.

### 4.11 `internal/testfix/fixture.go`

Seven new fixture constructors plus `Oracle.Predict` updates for `-L` mode. Each fixture's `Build` materializes the tree; the oracle pre-computes expected rows for both `-L` on and off where it matters.

| Fixture | Tree | Notable predictions |
| --- | --- | --- |
| `NewBigDirSplit` | A single dir with 9000 entries (mix of 1-byte files and empty subdirs). | Exercises ≥2 mid-stream `Continued: true` splits. ErrCounts must reset between batches. |
| `NewUnreadableSubdir` | A dir tree with one subdir `chmod 0`. | `--verbose` logs once per occurrence; non-verbose logs the sentinel once. `Oracle` predicts `PermDenied=1`, `ErrUnreadable=true`, and the dir's `SelfBytes` from the pre-stat. Skipped under `os.Geteuid() == 0`. |
| `NewSymlinkAsOperand` | Single symlink to a 100-byte file. | Two oracle predictions: (a) without `-L`, the operand is a symlink leaf (link inode's blocks/path-len); (b) with `-L`, the operand is the target file (full 100 bytes). |
| `NewSymlinkToDirTrailingSlash` | `/r/link -> /r/d` plus `/r/d/{f1,f2}`. Operand passed as `/r/link/`. | Trailing-slash + Lstat=symlink → second Stat → walks `/r/d` per § 6.3 step 2. Confirmed end-to-end. |
| `NewInTreeSymlinkNoFollow` | `/r/f` (regular, 100 bytes) + `/r/link -> f`. Walking `/r`. | Without `-L`: the symlink contributes its own bytes (link-inode blocks or path-length). `/r/f` and `/r/link` both appear; bytes don't double-count even though they reference the same content (different inodes). |
| `NewBrokenSymlinkInTree` | `/r/broken -> nonexistent`. Walking `/r`. | Without `-L`: fine, link-inode accounted (matches § 3.6 "broken symlinks are fine"). With `-L`: emits `cannot access <path>: No such file or directory` to stderr unconditionally (matches `du -L` and SPEC § 3.6) + `Other++`; broken symlink contributes 0 bytes. |
| `NewFifoSpecial` | One FIFO created via `syscall.Mkfifo`. | Disk mode: `Bytes = st_blocks*512` (typically 0). Apparent: `Bytes = 0`. Test skipped on platforms without `mkfifo` (Windows). |

Each constructor returns a `*Spec` whose `Build` registers leaves/dirs into the Oracle as in Phase 1. The Oracle's `Predict` extends to accept a mode flag with `-L` semantics:

```go
type Mode struct {
    Apparent     bool
    Dereference  bool                          // -L
    CountLinks   bool                          // -l
    OneFS        bool                          // -x
    Shallow      bool                          // --shallow (skip Phase C in oracle prediction)
    Excludes     *stdlib.CompiledExclude       // --exclude patterns (nil = match nothing)
}
```

When `Mode.Dereference == true`:
1. Every fixture-registered symlink's target inode is looked up. If the target is a registered leaf, the symlink's expected `Bytes` matches the target's accounted bytes; the leaf-dedup map uses the target's `(dev, ino)`.
2. Every fixture-registered symlink-to-dir is "walked" — its entries enter the oracle as if reached via the link path.
3. **Broken targets:** the oracle emits no expected row for that entry, bumps expected `OtherErrors` count by 1, and (for the e2e test layer) expects a single `cannot access ...` line on stderr per broken target.
4. **Cycle:** the oracle's symlink-resolution detects a cycle by tracking ancestor `(dev, ino)` pairs (same algorithm as the walker). On match: the affected entry is **silently skipped** (no row, no `OtherErrors` bump). Verbose-mode oracle prediction includes a `--verbose` log line; non-verbose mode has nothing user-visible.

`Mode.CountLinks` skips the lex-attribution step (every sighting gets full bytes — already supported by Phase 1's oracle for hardlinks; extend to symlink aliases under `-L`).

`Mode.OneFS` requires the oracle to know each fixture node's `st_dev`. `StatBits` already records it; the Oracle filter compares against the root's `Dev` and **silently** drops directory subtree paths (matches walker silence; no `OtherErrors` bump).

`Mode.Shallow` causes the oracle to **skip its Phase C analogue**: dir-row `Bytes`/`Files` predictions = each node's `OwnBytes`/`OwnFiles`; section `Bytes`/`Files` = section root's `OwnBytes`/`OwnFiles`; `Totals.Bytes` = `Σ root.OwnBytes`.

`Mode.Excludes` (non-nil): the oracle filters every fixture entry against the matcher before registration — same as the walker, basename + root-relative-path test. Excluded directories are pruned entirely from the prediction.

`AIDEV-NOTE:` on the oracle being an **independent reimplementation** — duplicated logic catches reducer mistakes. The Phase 1 anchor comment in `Oracle.Predict` stays applicable; extend it for `-L`, Shallow, and Excludes paths.

### 4.12 `cmd/dude/e2e_test.go`

Extend with:

1. **Per Phase-2 fixture: oracle round-trip** in both disk and apparent modes (existing); plus once-per-fixture `-L` round-trip when relevant (skipped for non-symlink fixtures); plus `-l` overlap test (extending Phase 1's HardlinkAcrossDirs); plus `-x` skip test (using a fake bind-mount fixture — `Linux + CAP_SYS_ADMIN`; otherwise `t.Skip`); plus `--shallow` and `--exclude` round-trips using the new `Mode.Shallow` / `Mode.Excludes` oracle paths.
2. `du -l` parity on `HardlinkAcrossDirs` (which used to deviate from `du` under default lex attribution; `-l` makes them agree).
3. `du -L` parity on `SymlinkAsOperand` (non-overlap fixture).
4. `du -x` parity check skipped unless a bind-mount is available; smoke test asserts dude doesn't crash on the fixture either way.
5. **Interaction matrix (SPEC § 13 DoD: "`-L`/`-l`/`-x` combinations match `du`"):** every pairwise and triple combination is tested against the oracle, plus `du`-parity when the underlying fixture is non-overlapping. Cases:
   - `-L -l`: symlink alias dedup is disabled by `-l`, so every symlink-as-leaf sighting accounts independently. Oracle predicts; `du -L -l` provides ground truth on non-overlap fixtures.
   - `-L -x`: `-L` follows symlinks; `-x` blocks descent into a different-fs directory **after** the symlink resolves. Test that a symlink pointing to a different-fs dir doesn't slip past `-x`.
   - `-l -x`: independent flags; sanity check no regression.
   - `-L -l -x`: triple combination, oracle round-trip.
6. **Color smoke:** `dude --color=never /tmp` produces byte-identical SIZE-column output to `dude /tmp | tee` (pipe disables color via the `auto` default). `dude --color=always /tmp | head -1` includes `\x1b[` (forced into pipe per § 1 deviation).
7. **Progress UI smoke (in-process):** with `os.Stderr` redirected to a pipe, `--progress=always` causes the `\r\x1b[2K` redraw bytes to appear on stderr; `--quiet` produces zero stderr writes beyond actual errors; `--quiet --progress=always` is silent (quiet wins).
8. **Bit-identity:** extend the existing 10×-rerun matrix to add the new flags. The set of **orthogonal** combinations (those that don't change accounted bytes — only display) is:
   - Phase 1 baseline (4 combos): `[]`, `--bytes`, `--apparent-size`, `--bytes --apparent-size`.
   - Phase 2 additions (5 combos): `--shallow`, `--si`, `--sort=name`, `--sort=count`, `--reverse`.
   = **9 orthogonal combos.** Skip `--color` (orthogonal but the JSON path is unaffected; covered by smoke). Skip `-L`, `-x`, `-l`, `--exclude` (they change accounted bytes — rerun bit-identity holds *within* a chosen flag value but cross-flag is meaningless for this oracle).

**Bit-identity test counts:**
- Fixtures: 9 (Phase 1) + 7 (Phase 2) = **16**.
- Orthogonal flag combos: **9**.
- Reruns per (fixture, combo): **10**.
- Per-(fixture, combo) baseline comparisons: **9** (each rerun against the first → N-1 pairs).
- Total assertions per CI run: 16 × 9 × 9 = **1,296** equality assertions across 16 × 9 × 10 = 1,440 invocations.

### 4.13 `internal/render/flat.go` (color + shallow)

Two minor surgeries:

1. Add `colorMode ColorMode, isTTY bool` parameters to `Flat()`. Wrap the SIZE column in `colorize(...)`. Existing tests stay byte-identical when `color=never`; new tests cover `always` and `auto` modes.
2. Under `--shallow`, the renderer's behavior is **unchanged** — it reads `node.Bytes` / `node.Files`, which the reducer pre-populates from `OwnBytes`/`OwnFiles` (§ 4.4.1). The disclaimer "(root inode attributed to operand: ...)" still applies. The footer's `total · files · dirs` shows shallow values (sum of operand-root `Bytes` over all roots = sum of `OwnBytes` per root). This is the user-expected `du --shallow` semantics: each operand row shows only its direct contents.

### 4.14 `internal/render/json.go` (shallow)

Same as flat: reads `node.Bytes`/`Files`. No JSON schema change. Stable-subset bit-identity (after `StripVolatile`) holds across both shallow and non-shallow.

### 4.15 Tests

Each new file gets `_test.go` covering:

| File | Tests |
| --- | --- |
| `internal/walk/stdlib/exclude_test.go` | Compile success/fail; basename vs path matching; `**` recursion; multi-pattern; nil-safe. |
| `internal/walk/stdlib/walker_test.go` (extended) | `-L` follows symlink leaf; `-L` walks symlink dir; `-L` cycle detected via `Ancestors`; `-L` broken symlink → `Other++`; `-x` skips cross-fs subdir; `-x` keeps cross-fs file; `--exclude` drops by basename, by path, by `**` glob. |
| `internal/progress/progress_test.go` | Counters land; Stop is idempotent; final ClearProgress called on Stop; nil-Progress is no-op (reducer side); goleak clean. |
| `internal/units/units_test.go` (extended) | `1000 → "1.0 kB"`; `1024 → "1.0 KiB"`; `999 → "999 B"` SI; padding parity with Phase 1. |
| `internal/render/color_test.go` | `auto` honors isTTY; `always`/`never` override; SIZE column unchanged when `colorMode=never`; ANSI present when `always`. |
| `internal/reduce/reducer_test.go` (extended) | `--shallow` skips rollup; per-root `node.Bytes` equals `OwnBytes`; totals aggregation under shallow; `--count-links` regression (Phase 1 already covers but exercise via fixture). |
| `internal/testfix/fixture_test.go` (extended) | Each new fixture round-trips its Oracle in disk + apparent + `-L` modes where relevant. |
| `cmd/dude/main_test.go` (extended) | New flags parse; invalid `--sort` / `--color` / `--progress` values exit 1; `--exclude` invalid pattern exits 1. |
| `cmd/dude/e2e_test.go` (extended) | Per § 4.12 above. |
| `internal/render/json_test.go` (extended) | Two new Go fuzz tests for SPEC § 11.3 "Fuzzing (Phase 2+): formatter and JSON renderer": (1) `FuzzStripVolatile` feeds arbitrary bytes into `StripVolatile` and asserts no panic + valid-JSON-inputs round-trip through `json.Unmarshal`. (2) `FuzzJSONRender` builds a `*reduce.Result` from fuzzed inputs (path strings, byte counts, error counts) and calls `render.JSON` — asserts no panic + the output is valid JSON that round-trips through `StripVolatile`. The JSON-renderer fuzz covers the actual production path; the StripVolatile fuzz covers the post-process oracle. |
| `internal/units/units_test.go` (extended) | New Go fuzz test: `FuzzFormat` calls both `Format` and `FormatSI` with arbitrary `int64` values; asserts no panic, output is non-empty, output length ≤ a sane cap. |

---

## 5. Tasks (ordered into buildable milestones)

Each milestone is one commit; `make build fmt-check tidy-check vet test race lint` must pass at every milestone boundary.

### Milestone 1 — Phase-1-deferred fixtures

Ship the 7 deferred fixtures (`NewBigDirSplit`, `NewUnreadableSubdir`, `NewSymlinkAsOperand`, `NewSymlinkToDirTrailingSlash`, `NewInTreeSymlinkNoFollow`, `NewBrokenSymlinkInTree`, `NewFifoSpecial`). Extend `Oracle.Predict` for any Phase 1 features they touch. `Mode` extensions (Dereference/CountLinks/OneFS) are stubbed but not yet exercised by tests — they go live in later milestones.

Verify: `go test ./internal/testfix/...` round-trips for each fixture. Existing Phase 1 fixtures unchanged.

### Milestone 2 — `--si` + `--sort` + `--reverse`

- Extend `internal/units` with `FormatSI`; add CLI plumbing.
- Add `internal/render.ParseSortOpts`; wire `--sort` + `--reverse` through `Flat` and `JSON`.
- Tests: each `--sort` key against a fixture with discriminating data (multi-row dir); `--reverse` flips primary; bit-identity holds in all four orientations.

Verify: `make test`. Smoke: `./dude --si /tmp` shows "kB" units; `./dude --sort=name --reverse /tmp` reverses primary lex order.

### Milestone 3 — `--shallow`

- Reducer: confirm Phase C skip works (Phase 1 has the gate); add final pass that copies `OwnBytes → Bytes`, `OwnFiles → Files` per node; fix totals aggregation to `Σ root.OwnBytes` / `Σ root.OwnFiles` under shallow.
- Extend `Oracle.Predict` with `Mode.Shallow` (§ 4.11): the oracle's analogue skips its Phase C step and predicts per-node `Bytes = OwnBytes`.
- CLI flag wiring.
- Tests: shallow oracle round-trip on `SmallFlatTree` and `OverlappingDirOperands`; rerun bit-identity under `--shallow` (10 reruns post-`StripVolatile` byte-equal); **no `du --max-depth=0` parity claim** (the semantics don't match — `du` rolls up at its depth boundary; `dude --shallow` shows ONLY direct contents).

Verify: `make test`. Smoke: `./dude --shallow /tmp` shows only direct contents; `./dude --shallow --json /tmp | jq '.totals.bytes'` equals the operand root's own bytes (no rollup).

### Milestone 4 — `--exclude`

- `go get github.com/bmatcuk/doublestar/v4`; `go mod tidy`.
- `internal/walk/stdlib/exclude.go` + tests.
- Wire `DirJob.RelPath` propagation; walker filter hook in `processJob`.
- Tests: basename pattern, path pattern, `**`, repeated, bad pattern at CLI parse → exit 1.

Verify: `make test race`. Smoke: `./dude --exclude='*.tmp' /tmp` filters `.tmp` files; `./dude --exclude='**/.git/**' /home/user/repos` skips `.git` dirs.

### Milestone 5 — `-x` / `--one-file-system`

- Walker: capture `rootDev` per `WalkRoot`; per-entry **silent** skip for directories with `dev != rootDev` (no verbose log, no counter — SPEC § 10).
- Tests: synthetic fake (inject `Lstat` results with mismatched `Dev` via the existing `fsiface` test seam); bind-mount fixture marked `t.Skip` unless `CAP_SYS_ADMIN` available.

Verify: `make test race`. Smoke: `./dude -x /` doesn't descend into `/proc` / `/sys` / `/run` (real filesystem boundaries on a typical Linux).

### Milestone 6 — `-l` / `--count-links`

- CLI flag wiring (one line).
- Tests: end-to-end on `HardlinkAcrossDirs` and `HardlinkAcrossRoots` fixtures; assert `du -l` parity; assert `Sections[i].Bytes` matches the oracle's no-dedup prediction.

Verify: `make test`. Smoke: `./dude -l /tmp/hardlinks` doubles hardlinked bytes vs `./dude /tmp/hardlinks`.

### Milestone 7 — `-L` / `--dereference` (full)

Single milestone covering BOTH leaf and dir-target paths so the milestone boundary leaves a binary with `-L` fully functional, not half-broken. The CLI flag is added here, not in a prior milestone.

- Extend `fsiface.go` with `Stat` (§ 4.2.5).
- Walker per-entry path: `Stat` instead of `Lstat` for symlinks under `-L`; classify target as file / symlink / special / **directory**; build `Entry` from target's stat for non-dir targets; **push a `DirJob` for dir targets** with the symlink path but resolved `(dev, ino, blocks)`. Leaf dedup catches multiple symlinks → same target.
- **Broken symlink**: unconditional error via `ConsoleWriter.Errf` (NOT verbose-gated) + `Other++` (matches `du -L`).
- **Cycle guard**: check resolved `(dev, ino)` against `job.Ancestors ∪ {(job.Dev, job.Ino)}`; **silent** skip on match; verbose-mode logs the skip; NO counter bump.
- Pre-stat in `main.go`: `-L` root operand resolves via `Stat`; broken `-L` root → exit 1.
- CLI flag wiring.
- Tests:
  - `SymlinkAsOperand` fixture under `-L` (oracle predicts target's bytes).
  - Two symlinks → same file (dedup via leafInodes).
  - `SymlinkToDirTrailingSlash` fixture under `-L`.
  - `InTreeSymlinkNoFollow` fixture under `-L` (now resolves).
  - Synthetic cycle fixture (`/r/loop -> .`): exits 0; verbose-log present; counters unchanged.
  - Alias fixture (`/r/a` + `/r/link -> a`): both register sightings; Phase B.1 picks lex-min owner; loser row is 0.
  - `BrokenSymlinkInTree` fixture under `-L`: unconditional stderr message; `Other++` in totals; exit 0.
  - Broken `-L` root → exit 1.
- `du -L` parity test on `SymlinkAsOperand` (non-overlap, leaf-resolve).

Verify: `make test race`. Smoke: `./dude -L /var/log` follows symlinks without crash; `./dude -L /tmp/cycle-fixture` exits 0 with the verbose cycle log on `--verbose` and a clean stderr otherwise; `goleak` clean.

### Milestone 8 — `--color`

- `internal/render/color.go` + tests.
- Extend `Flat` signature; thread `colorMode` and `stdoutIsTTY` through the render path.
- Stdlib-only TTY detection (`(*os.File).Stat()` + `os.ModeCharDevice`).
- Tests: per-mode; SIZE column delta; JSON path untouched.

Verify: `make test`. Smoke: `./dude --color=always /tmp | cat` shows ANSI (forced into pipe); `./dude --color=never /tmp` does not even when stdout is a TTY; `./dude --color=auto /tmp` colored on TTY, plain in pipe.

### Milestone 9 — Progress UI + `--quiet` + `--progress`

- `go get github.com/schollz/progressbar/v3`; `go mod tidy`.
- `internal/progress/progress.go` + tests (counters include error trio: `errPermDenied`, `errNotFound`, `errOther`).
- `internal/console.Writer.SetProgress` / `ClearProgress` + redraw protocol + `SetForceProgress` for `--progress=always` non-TTY override.
- Wire `ReducerOptions.Progress`; reducer's Phase A increments file/byte counters, AddErrs on every non-empty batch.Errs, AddDir on Continued:false.
- CLI: parse `--progress` / `--quiet`; instantiate Progress per § 4.10 step 3 precedence; `defer progress.Stop()` in `runDude`.
- Tests: counters in fake-writer; `--quiet` produces no stderr writes; `--verbose` suppresses progress (mutually exclusive per § 6.7); `--quiet` beats `--progress=always`; goleak clean across all flag combinations.

Verify: `make test race`. Smoke: `./dude /home` shows live progress on TTY; `./dude --quiet /home` silent; `./dude /home | head` no progress (auto suppression); `./dude --progress=always /home 2>&1 >/dev/null | grep -c $'\x1b\\[2K'` is positive (force-into-pipe).

### Milestone 10 — Phase 2 polish + fuzzing + DoD pass

- Add `FuzzStripVolatile` + `FuzzJSONRender` (both in `internal/render/json_test.go`) and `FuzzFormat` (in `internal/units/units_test.go`) for SPEC § 11.3 ("Fuzzing (Phase 2+): formatter and JSON renderer"). Use Go's built-in `testing.F` fuzzing API; corpus is committed under `testdata/fuzz/`. `FuzzJSONRender` exercises the actual `render.JSON` path against fuzzed `*reduce.Result` inputs (not just `StripVolatile`'s post-process).
- Update `CHANGELOG.md`: "Phase 1 (released) / Phase 2 (in progress)".
- Run every DoD item in § 6 manually, including the interaction matrix (§ 4.12 step 5).
- One pass through `grep -rn "AIDEV-" .` to confirm anchors are accurate, no stale references.
- Push, verify CI green.

---

## 6. Definition of Done

Each item must hold:

- [ ] `make build` produces `./dude` with all Phase 2 flags listed in `--help`.
- [ ] `make fmt-check tidy-check vet test race lint` all pass.
- [ ] Every Phase 1 fixture **still** passes `Oracle.Predict` round-trip in disk and apparent modes. (Phase 2 must not regress Phase 1.)
- [ ] Every **new** fixture (7 of them) passes `Oracle.Predict` round-trip in disk and apparent modes.
- [ ] **`-l`**: `dude -l <operands>` on overlapping fixtures matches `du -l <operands>` per-operand totals (non-dedup'd). Per-section bytes match `Oracle.Predict(..., Mode{CountLinks: true})`.
- [ ] **`-L`**: `dude -L <operand>` follows symlinks on `SymlinkAsOperand`, `SymlinkToDirTrailingSlash`, `InTreeSymlinkNoFollow` fixtures. Cycle fixture (`-L /r/loop -> .`) exits 0 with **NO** error-counter bump and a verbose log line only when `--verbose`. Broken-symlink fixture under `-L` mid-walk emits `cannot access X: No such file or directory` to stderr **unconditionally** (NOT verbose-gated) and bumps `Other`. Broken `-L` symlink as a root operand exits 1. **`-L` target-stat error classification** (§ 4.2.3 step 3): `EACCES`/`EPERM` on a target stat routes through `ConsoleWriter.ReportPerm` + bumps `PermDenied` (NOT `Other`); other I/O errors (`EIO`, etc.) bump `Other` + `--verbose` logs the path (no unconditional Errf).
- [ ] **`-L` du-parity**: `dude -L --json --bytes <operands>` `totals.bytes` matches `du -L -B1 <operands>` summed across operand-summary lines for non-overlapping fixtures.
- [ ] **`-x`**: `dude -x` **silently** skips directory entries with `st_dev != rootDev` on a bind-mount fixture (or via injected-stat tests where bind mounts are unavailable). No error-counter bump, no verbose log. Non-directory cross-fs entries still accounted.
- [ ] **`--exclude`**: pattern `*.tmp` drops `.tmp` files; `**/.git/**` drops `.git` subtrees; bad pattern errors at CLI parse → exit 1; root operand itself is not exclusion-tested (matches `du --exclude`).
- [ ] **`--shallow`**: under `--shallow`, `Phase C` is skipped and a final pass copies `OwnBytes → Bytes` / `OwnFiles → Files` per node. `Totals.Bytes = Σ root.OwnBytes`. Renderer reads `Bytes`/`Files` unchanged. **No `du` parity claim** under `--shallow` — verification is via the oracle (`Mode{Shallow: true}`). 10× rerun bit-identity holds under `--shallow`.
- [ ] **Interaction tests** (SPEC § 13 DoD: "`-L`/`-l`/`-x` combinations match `du`"): `-L -l`, `-L -x`, `-l -x`, and `-L -l -x` all pass oracle round-trip. `du` parity verified for each on non-overlap fixtures where applicable.
- [ ] **`-L -x` semantic correctness** (§ 4.2.3 step 6.2): a symlink whose **resolved target** is a directory on a different `st_dev` is silently dropped when `-L -x` are both on. Fixture: a fixture-controlled symlink pointing to a fake-`Dev` directory (via injected stat) — the post-`-L` re-check must catch it; if it slipped past, the subtree would be walked and the dud bytes would appear in the section.
- [ ] **`--si`**: `1000 B → "1.0 kB"`, `1024 B → "1.0 KiB"` (under `--si=false`). Padding parity with Phase 1.
- [ ] **`--sort=name|count`**: rows sort by the chosen key with `(path, RootIdx)` tiebreaks; bit-identity holds across 10 reruns under each key.
- [ ] **`--reverse`**: flips primary only; tiebreaks remain ascending; bit-identity holds.
- [ ] **`--color=auto`**: ANSI when stdout is TTY; absent when piped. `--color=always`: ANSI always (including into a pipe — explicit `ls --color=always`-style deviation from SPEC § 13, bounded to opt-in). `--color=never`: never. JSON output is **never** colored regardless of `--color`.
- [ ] **Progress UI suppression precedence** (SPEC § 6.7): `--quiet` and `--verbose` ALWAYS suppress. After that, `--progress=never` suppresses; `--progress=auto` follows stderr-isTTY; `--progress=always` emits even into a pipe. `--quiet --progress=always` is silent (quiet wins). `goleak.VerifyNone(t)` passes across all flag combinations.
- [ ] **Progress error counters**: per-batch `ErrCounts` (PermDenied / NotFound / Other) flow through `Progress.AddErrs`; the progress line surfaces them as they accumulate (test on the `UnreadableSubdir` fixture).
- [ ] **`--si` is text-only**: `dude --json --si` is byte-identical (post-`StripVolatile`) to `dude --json`. JSON bytes fields stay `int64` per schema v1.
- [ ] **Fuzz tests** (SPEC § 11.3 — formatter AND JSON renderer): `go test -fuzz=FuzzStripVolatile -fuzztime=10s ./internal/render`, `go test -fuzz=FuzzJSONRender -fuzztime=10s ./internal/render`, and `go test -fuzz=FuzzFormat -fuzztime=10s ./internal/units` all run clean (no crashes, no diff failures on corpus).
- [ ] **10×-rerun bit-identity** extended: 16 fixtures × 9 orthogonal flag combos × 10 reruns = 1,440 invocations producing **1,296 per-(fixture,combo) baseline comparisons** (`StripVolatile` applied).
- [ ] **Cancellation tests** still clean under every new flag: SIGINT mid-walk → exit 2 + `(interrupted)` footer + goleak clean, including under `-L` (no leaked watcher on cycle skips).
- [ ] **Cross-fixture safety**: any test that mutates filesystem state cleans up via `t.Cleanup`. Symlink fixtures restore on tear-down.
- [ ] `--version` / `-v` and Phase 1 flags still work (regression).
- [ ] CHANGELOG updated; `PHASE_2.md` remains in repo (`git ls-files` shows it).
- [ ] CI workflow green; no new permission-broadening or skipped-test changes.

---

## 7. Out of scope (explicitly)

- Anything listed in § 1 "Out of scope".
- Tree mode (`--tree`, `--depth N`), bars, histograms — **Phase 3**.
- Linux fast path (`internal/walk/linux`) — **Phase 4**.
- io_uring — **Phase 5**.
- `--walker=auto|linux|stdlib` flag (no second implementation to choose from yet) — **Phase 4**.
- Bench harness; throughput comparisons against `du`.
- Network filesystem stalls beyond "workers in-syscall don't crash" — documented in SPEC § 10.
- Snapshot/diff mode, watch mode, interactive TUI — explicit non-goals from SPEC § 2.

---

## 8. Anchor comments

Hot paths in Phase 2 that warrant `AIDEV-NOTE:`:

- `internal/walk/stdlib/walker.go` — per-entry filter ordering (`Lstat → -x → --exclude → -L`, with a second `-x` re-check on the `-L`-resolved target before pushing); `-L` Stat-vs-Lstat selector; cycle check includes the current node; symlink-path-vs-resolved-stat duality in pushed `DirJob`.
- `internal/walk/stdlib/exclude.go` — basename-and-path dual matching deviation from `du`.
- `internal/reduce/reducer.go` — Shallow's `OwnBytes → Bytes` copy pass; Progress hook nil-safety.
- `internal/progress/progress.go` — `Stop()` must wait before the renderer runs; single-use struct (Start after Stop is undefined).
- `internal/console/console.go` — progress-line redraw protocol on every stderr write.
- `internal/render/color.go` — `--color=always` forces into pipe (deliberate `ls` divergence).
- `internal/testfix/fixture.go` — Oracle.Predict's `-L` mode is an independent reimplementation of walker symlink resolution; intentional duplication.

Grep with `grep -rn "AIDEV-" .` before any work in those areas.

---

## 9. Verification commands (final pass)

After Milestone 11, run these in order. All should succeed:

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
./dude --help               # expect: usage block with all Phase 1 + Phase 2 flags
./dude /tmp                 # expect: real output, --color=auto-detected from TTY
./dude --color=never /tmp   # expect: no ANSI escapes
./dude --color=always /tmp | head -1  # expect: \x1b[ in output
./dude --json --shallow /tmp | jq '.entries[0].bytes'  # expect: row's OwnBytes
./dude --si /tmp | head -5  # expect: kB / MB / GB units
./dude --sort=name /tmp     # expect: rows in lex ASC order
./dude --sort=name -r /tmp  # expect: rows in lex DESC order
./dude --exclude='*.log' /var/log   # expect: no .log rows
./dude -L /tmp              # expect: follows symlinks (no crash)
./dude -x /                 # expect: doesn't descend into /proc /sys /run

# Determinism smoke (full orthogonal matrix — 9 combos).
# Combos must match §4.12 step 8: Phase 1 baseline (4) + Phase 2 additions (5).
for combo in '' '--bytes' '--apparent-size' '--bytes --apparent-size' \
             '--shallow' '--si' '--sort=name' '--sort=count' '--reverse'; do
    for i in 1 2 3; do
        # NB: $combo intentionally unquoted so multi-word combos split correctly.
        # shellcheck disable=SC2086
        ./dude --json $combo /var/log > "/tmp/dude.${combo// /_}.$i.json"
    done
    diff <(jq 'del(.started_at, .elapsed_ms)' "/tmp/dude.${combo// /_}.1.json") \
         <(jq 'del(.started_at, .elapsed_ms)' "/tmp/dude.${combo// /_}.2.json") || { echo "combo=$combo not deterministic"; exit 1; }
    diff <(jq 'del(.started_at, .elapsed_ms)' "/tmp/dude.${combo// /_}.2.json") \
         <(jq 'del(.started_at, .elapsed_ms)' "/tmp/dude.${combo// /_}.3.json") || { echo "combo=$combo not deterministic"; exit 1; }
    # Expect: no diffs for any combo.
done

# du parity (non-overlap, -L)
du -L -B1 -s /tmp/symlinkfixture | awk '{s+=$1} END {print s}'
./dude -L --json --bytes /tmp/symlinkfixture | jq .totals.bytes
# Expect: equal.

# du parity (-l on overlapping hardlinks)
du -l -B1 -s /tmp/hardlinkfixture
./dude -l --json --bytes /tmp/hardlinkfixture | jq '.sections[].bytes'
# Expect: each section equals each `du -l -s` line.

# Interaction matrix (SPEC § 13 DoD: "-L/-l/-x combinations match du" on fixtures)
for combo in '-L -l' '-L -x' '-l -x' '-L -l -x'; do
    # Oracle round-trip via go test
    go test ./cmd/dude -run TestE2E_InteractionMatrix -v -args "combo=$combo" || exit 1
done

# Progress UI smoke
./dude --progress=always /home 2>/tmp/progress.err >/dev/null
grep -c $'\x1b\\[2K' /tmp/progress.err   # expect: > 0 (progress redraws fired)
./dude --quiet /home 2>/tmp/quiet.err >/dev/null
[ ! -s /tmp/quiet.err ] && echo "OK: quiet"   # expect: stderr empty

# Cancellation
( ./dude /home & PID=$!; sleep 0.2; kill -INT $PID; wait $PID; echo "exit=$?" ) | grep -q "exit=2"
# Expect: exit code 2 on SIGINT mid-walk, --color/--progress active or not.

# CI (push the branch)
git push origin <branch>
# Then verify the GitHub Actions run is all green.
```

If all of the above passes, Phase 2 is done. Proceed to drafting PHASE_3.md (tree mode + histograms).
