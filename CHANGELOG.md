# Changelog

## [Unreleased]

### Phase 2 — Ergonomics & du-flag parity (in progress)

#### CLI surface

- `-l`, `--count-links`: every hardlink sighting counts full bytes
  (matches `du -l`). Reducer Phase B.1/B.2 short-circuit was shipped
  in Phase 1; M6 wired the flag.
- `-L`, `--dereference`: symlinks become transparent. Leaf targets'
  `(dev, ino)` enter the leaf dedup map; dir targets are walked as
  new `DirJob`s with cycle protection (`Ancestors ∪ {current}`) and
  a post-resolution `-x` recheck. Broken in-tree symlinks emit
  `cannot access X: No such file or directory` on stderr
  unconditionally (`du -L` parity) and bump `Other`; broken `-L`
  root symlinks exit 1. Cycle skips are silent (verbose-only log via
  the dedicated `SetCycleReporter` channel; no error-counter bump).
- `-x`, `--one-file-system`: directory entries with `st_dev !=
  rootDev` are silently dropped (per-root; threaded through
  `WalkRoot` so multi-operand walks compare independently).
  Non-directory cross-fs entries are still accounted.
- `--exclude PATTERN`: repeatable. `doublestar/v4` for `**` support.
  Patterns match basename AND root-relative path (more permissive
  than `du --exclude`'s basename-only — documented deviation).
  Operand itself is never excluded (matches `du` semantics).
- `--shallow`: reducer skips Phase C rollup, then copies
  `OwnBytes`→`Bytes`/`OwnFiles`→`Files` per node so the renderer
  stays branch-free. Totals = Σ root.OwnBytes / Σ root.OwnFiles.
- `--si`: 1000-based prefixes (`kB`/`MB`/`GB`/…). JSON output is
  unaffected (schema v1 always emits raw int64). Display-only flag.
- `--sort=size|name|count`, `-r`/`--reverse`: deterministic
  comparator with primary key + (path, RootIdx) tiebreak. Reverse
  flips primary only.
- `--color=auto|always|never`: SIZE column cyan when nonzero
  (default-color for zero rows). `auto` follows stdout-isTTY via
  stdlib `os.ModeCharDevice` (no isatty dep). `always` deliberately
  forces ANSI even into a pipe (matches `ls --color=always`; explicit
  deviation from SPEC § 13). The SIZE header is also colored so
  `--color=always | head -1` shows ANSI on the first line. JSON
  output is never colored.
- `-q`/`--quiet`, `--progress=auto|always|never`: progress UI control.
  Suppression precedence: `--quiet` and `--verbose` always win,
  `--progress=never` next, `--progress=auto` follows stderr-isTTY,
  `--progress=always` forces emission even into a non-TTY (sets
  `Writer.forceProgress`).

#### Progress UI

- `internal/progress` package: per-entry atomics (files, bytes) +
  per-batch error trio (PermDenied/NotFound/Other) + per-dir count +
  current-walking path. 100 ms ticker re-renders via
  `ConsoleWriter.SetProgress`; an initial render fires immediately so
  sub-100 ms walks still emit at least one line under
  `--progress=always`.
- Reducer's Phase A hooks `AddEntry` (every entry incl.
  `RootEntry`-as-leaf), `AddErrs` (on non-zero `batch.Errs`), and
  `AddDir` (on `Continued:false` batches).
- `ConsoleWriter` redraw protocol: every `Errf`/`ReportPerm`/
  `ReportVerbose` clears the progress line first, writes the message,
  then restores the line — no torn overlap.
- Explicit `progress.Stop()` is called AFTER the reducer returns and
  BEFORE the renderer writes (the deferred Stop is panic-insurance
  only). `Stop()` is concurrency-safe (`sync.Once` + atomic `started`
  guard).
- **Deviation from PHASE_2.md § 4.5/§ 14**: `schollz/progressbar/v3`
  was not adopted — the hand-rolled `\r\x1b[2K<line>` redraw via
  `ConsoleWriter` is simpler, deterministic, and matches dude's
  single-line scanning UX without dragging in a library whose
  multi-bar/ETA features we don't need.

#### Reducer

- `ReducerOptions.Shallow` final pass `copyOwnToTotal` (renderer
  branch-free under shallow).
- `ReducerOptions.CountLinks` Phase B short-circuit (Phase 1 stub
  consumed by M6).
- `ReducerOptions.Progress` (`ProgressHook` interface defined in
  internal/reduce to avoid the dependency cycle).

#### Walker

- `fsiface.dirSource.Stat` (follow-symlinks) added alongside Lstat.
  Test seam `fakeFS.Stat` mirrors the production API for injected
  `-L` target resolution.
- Per-entry filter pipeline now: `Lstat` → `-x` → `--exclude` → `-L`
  target stat → post-resolve `-x` recheck → accounting (SPEC § 6.2
  step 3).
- `DirJob.RelPath` propagated at `pushSubdirs` (`filepath.Join(parent.
  RelPath, childEntryName)`) for `--exclude` root-relative matching.
- `rootDev` threaded through `workerLoop` → `processJob` per-`WalkRoot`
  (no Walker-level caching; multi-operand `-x` is per-root).
- `Walker.SetBrokenSymlinkReporter` + `SetCycleReporter`: dedicated
  unconditional / verbose-only channels for `-L` diagnostics, kept
  separate from the generic error logger so the user-facing strings
  don't read as "walk error: ...".

#### testfix

- 7 deferred fixtures shipped: `NewBigDirSplit` (8990 files + 10
  empty subdirs), `NewUnreadableSubdir` (chmod 0 via PostBuild +
  Oracle.MarkUnreadable), `NewSymlinkAsOperand`,
  `NewSymlinkToDirTrailingSlash`, `NewInTreeSymlinkNoFollow`,
  `NewBrokenSymlinkInTree`, `NewFifoSpecial`.
- `Spec.PostBuild` hook runs after on-disk materialization + oracle
  seeding (used by UnreadableSubdir for chmod 0 + MarkUnreadable).
- `Oracle.Mode` bit-modifiers: `Shallow()` and `CountLinks()` drive
  full per-section oracle predictions. `Dereference()` is reserved as
  a bit (no oracle wiring yet); `-L` round-trip coverage today is via
  end-to-end CLI tests (`TestDereferenceLeafDedup`,
  `TestDereferenceDirAliasDedup`, `TestE2E_DereferenceDuParity`)
  rather than the testfix oracle. Phase 3+ may wire the oracle if
  warranted.

#### Tests

- 10× rerun bit-identity matrix expanded to 10 orthogonal flag combos
  (Phase 1 baseline 4 + `--shallow` + `--si` + `--sort=name|count` +
  `--reverse` + `--sort=name --reverse`).
- du parity tests: `du -B1 -s`, `du -b -s` (Phase 1), `du -l -B1 -s`
  (M6), `du -L -B1 -s` (M7). Auto-skip without GNU `du` 9.x.
- Fuzz tests: `FuzzStripVolatile`, `FuzzJSONRender`,
  `FuzzFormat` — satisfy SPEC § 11.3 "Fuzzing (Phase 2+): formatter
  and JSON renderer".
- `goleak.VerifyNone(t)` continues to pass across walker + coordinator
  + progress tests (reducer tests don't use goleak — the reducer is
  single-goroutine and its tests feed the sink synchronously).

### Phase 1 — MVP walker, two-phase reducer, exact-testable output (released)

#### Walker

- `internal/walk/stdlib` Phase 1 walker — coordinator-owned unbounded FIFO
  + N workers per `WalkRoot` call (default `runtime.NumCPU()`).
- Per-job pipeline implements SPEC § 6.2 steps 1–6: open / readdir / lstat
  / classify metadata errors / stream into 4096-cap `DirBatch`es / emit
  final batch / push subdirs.
- Sink-send protocol: every send selects on `walkCtx.Done()` so a stalled
  reducer + cancellation drains in bounded time.
- `ErrCounts` (PermDenied / NotFound / Other) accumulated per-batch; reset
  after every `Continued: true` emit.
- Root-fatal error classification: depth-0 EACCES/ENOENT/Other abort the
  walk via `coord.SetRootError`; CLI exits 1.
- ENOENT non-root open-errors emit a 0-byte row (matches SPEC § 6.2 step
  1's "0-byte line" wording). EACCES preserves pre-stat'd self-bytes.
- `pushSubdirs` honors `ctx.Err()` so wide-fanout cancellation drains in
  bounded time.
- Per-path verbose logger (`SetVerboseLogger`) — invoked for ENOENT /
  Other; EACCES still routes through the perm sentinel.

#### Reducer

- Two-phase reducer per SPEC § 6.5 / PHASE_1.md § 4.5.
- Phase A streaming: per-batch DirNode creation with parent wiring (relies
  on emit-before-push), LeafResult append with Parent backptr, dir-inode
  and leaf-inode sighting registration, ErrCounts roll-up.
- Phase B.1: lex-(Path, RootIdx) dir-inode owner selection (or per-sighting
  full credit under `-l`).
- Phase B.2: lex-(FullPath, RootIdx) leaf-inode owner selection; winner
  bumps `Parent.OwnBytes` / `OwnFiles`.
- Post-pass order: `AttributedTo` computed first (while maps alive), then
  maps dropped, then `Leaves` pruned to `RenderDepth`.
- Phase C: post-order rollup of `Bytes` + `Files` per root tree.
- Unstarted-root attribution clause: an operand that never registered a
  sighting (cancelled before its walk) stays `AttributedTo = -1` even if
  its inode was already populated by an earlier overlapping operand.
- `--count-links` (-l, Phase 2 hook) clears `AttributedTo` for every root.
- Cancellation behavior: Phase B/C run on partial state if Phase A exited
  with `ctx.Err() != nil`; `Result.Interrupted` propagates to the CLI.

#### Render

- `internal/render/flat` — SPEC § 9.1 layout: "SIZE  PATH" header,
  per-section blocks (header on multi-operand only), 60-char divider,
  footer with totals + elapsed + `(interrupted)` marker.
- Attribution disclaimer "(root inode attributed to operand: ...)"
  appended to any section (dir OR leaf root) whose `AttributedTo != -1`.
- `internal/render/json` — schema v1 (SPEC § 9.4). Stable key order via
  struct field order; `attributed_to` omitted when `-1`; `interrupted`
  always emitted (even `false`).
- `StripVolatile` — drops `started_at` / `elapsed_ms` and re-encodes for
  the 10×-rerun bit-identity oracle.
- `internal/render/sort` — deterministic comparator: primary key + path
  ASC + rootIdx ASC tiebreak. `--reverse` flips primary only.
- `internal/units` — IEC formatter (B → KiB → ... → EiB, one decimal
  place) + raw `Bytes` formatter.

#### CLI

- `cmd/dude/main.go` — full Phase 1 pipeline:
  signal.NotifyContext → operand normalize (RequireDir before
  `filepath.Clean`) → pre-stat → reducer goroutine → per-operand walk or
  RootEntry → render → exit code.
- Phase 1 flag set: `--bytes` / `--human` / `-n,--top` / `--apparent-size`
  / `--json` / `--workers` / `--verbose`. `-v` stays on `--version`; `-h`
  remains cobra's default `--help` binding (documented PHASE_1.md § 4.12
  deviation).
- Exit-code matrix per SPEC § 3.5: 0 success (incl. permission skips);
  1 root-failure / invalid args; 2 SIGINT / ctx-cancelled (checked AFTER
  rendering so partial output flushes); 3 non-EPIPE write error (EPIPE
  exits 0 — matches `du`).
- POSIX trailing-slash rule: `dude file/` / `file/.` / `file/..` all
  error with ENOTDIR and exit 1.
- No-arg default: `dude` walks `.`.

#### Console + testfix

- `internal/console.Writer` — per-run-scoped perm-once sentinel.
  `ReportPerm` prints the first EACCES/EPERM message exactly once;
  under `--verbose` ALSO logs per-path. `ReportVerbose` /
  `Errf` are mu-guarded.
- `internal/testfix` — declarative `Spec` → on-disk via `Build(t)` +
  parallel `Oracle.Predict(operands, mode)` that re-implements SPEC § 6.5
  Phase B by hand. Standard fixtures shipped: SmallFlatTree,
  HardlinkAcrossDirs (Worked Example 1), OverlappingFileOperand (Worked
  Example 2), OverlappingDirOperands (Worked Example 3), EmptyTree,
  FileAsOperand, SparseAndZeroByte, HardlinkAcrossRoots, Exact4096Dir.

#### Tests

- Per-fixture e2e: `./dude --json --bytes <operands>` and
  `./dude --json --bytes --apparent-size <operands>` checked against
  Oracle.Predict (per-section Bytes / OwnBytes / Files /
  AttributedTo).
- `du -B1 -s` and `du -b -s` parity for non-overlapping fixtures
  (auto-skip if `du` is missing or not GNU 9.x).
- 10× rerun bit-identity via `StripVolatile`, every fixture × every
  Phase 1 flag combo (--bytes / --human × disk / --apparent-size) =
  360 comparisons per CI run.
- Subprocess SIGINT integration test: spawn binary, send `os.Interrupt`
  mid-walk, verify exit 2 + JSON `"interrupted": true`.
- `goleak.VerifyNone` in every walker / reducer / coordinator test.

### Phase 0 — Scaffold (released)
- Initial module, directory layout, Cobra wiring, CI, lint config, license.
- No functional walking or accounting yet.
