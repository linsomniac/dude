# Changelog

## [Unreleased]

### Phase 5 — io_uring batched statx (available; decision gate at operator review)

#### Performance

- `internal/walk/uring`: Linux-only walker (`//go:build linux && uring`)
  built on `io_uring` with batched `IORING_OP_STATX` SQE submission
  (256-entry batches per directory). Per-directory: getdents stays
  synchronous; the per-entry statx (Phase 4's hot path) is replaced
  by `submit one batch of N SQEs + reap N CQEs in one io_uring_enter
  syscall round-trip`. Per-CQE classification (kind / -x / -L follow /
  cycle / accumulate) uses the same shared helpers as the linux
  walker — only the metadata-fetch path differs.
- `internal/iouring`: ~400 LOC of minimal io_uring primitives
  (Ring lifecycle, SubmitStatxBatch, ReapCompletions, Probe). Built
  directly on `golang.org/x/sys/unix`'s `SYS_IO_URING_SETUP` /
  `SYS_IO_URING_ENTER` syscall-number constants via `unix.Syscall6`;
  the ABI structs (`IoUringParams`, `IoUringSqe`, `IoUringCqe`,
  `IoSqringOffsets`, `IoCqringOffsets`) and `IORING_*` constants are
  mirrored locally because `x/sys v0.45.0` does not export them.
  No third-party dep.
- `internal/walk/lxshared`: extracted pure-function helpers shared
  between the Phase 4 linux walker and the new uring walker
  (`ParseDirents`, `StatAt`, `ValidateStatxMask`, `StatxFileInfo`,
  `ClassifyKind`, `BuildEntry`, `EntryBytes`, `DirBytes`,
  `IsPermDenied`, `IsNotFound`, `IsCycle`, `OpenDirEINTR`). The linux
  walker's behavior is byte-identical before and after the
  extraction (verified by the Phase 4 cross-walker matrix).
- `ParseDirents` API redesign (M1): returns `(records,
  bytesConsumed, err)` so the uring walker can resume parsing across
  multiple 256-entry batches within one getdents buffer. Yield-false
  returns nil error instead of `io.EOF`. Callback semantics now an
  explicit accept/reject predicate (return true = parser advances
  past this record; return false = parser stops AT this record for
  redelivery).

#### CLI surface

- `--io-uring` boolean flag and `--walker=uring` extension. Opt-in
  only; `--walker=auto` still picks `linux` on linux.
  - Build-time absence: without `-tags=uring`, the flag is still
    registered (so `--help` lists it), but selecting it exits 1
    with `--walker=uring (and --io-uring) require the uring backend;
    rebuild with -tags=uring`.
  - Runtime probe (kernel io_uring + `IORING_OP_STATX` availability):
    silent fallback to the linux walker on probe-fail per SPEC § 13
    Phase 5 "runtime detection with silent fallback." Emits one
    `verbose` log line per `WalkRoot` so the operator can see the
    fallback once.
  - Combination matrix: `--io-uring` normalizes `--walker={auto,
    linux, uring} → uring`; `--walker=stdlib --io-uring` exits 1
    with `--io-uring requires the linux/uring walker, not
    --walker=stdlib`.

#### Correctness invariants (locked by tests)

- **Buffer lifetime**: per-worker `pathBufs` / `statxOut` / `reqBuf`
  / `dbuf` arenas are heap-allocated via `make()`. Goroutine stack
  growth during `io_uring_enter` would otherwise invalidate kernel
  pointers; heap addresses are stable under Go's non-moving GC.
  `SubmitStatxBatch` is blocking (`IORING_ENTER_GETEVENTS` +
  `min_complete = len(reqs)`), so the kernel holds no async
  pointer references after the syscall returns. `runtime.KeepAlive`
  anchors the request slice for GC visibility.
- **EINTR retry inside SubmitStatxBatch**: retries with `to_submit
  = 0` (SQEs already published); never returns to userspace until
  all CQEs are visible.
- **CQ-empty precondition**: `SubmitStatxBatch` asserts the CQ is
  drained at entry (else stale CQEs would satisfy the new
  `min_complete` wait early); callers MUST `ReapCompletions`
  between every batch.
- **Per-CQE statx mask validation**: every successful CQE runs
  through `lxshared.ValidateStatxMask` before classification; a
  kernel that succeeds (`Res == 0`) while clearing required mask
  bits is routed through `classifyMetadataErr` (Other++) instead
  of silently using zero-valued accounting.
- **Per-CQE protocol validation**: `cqe.UserData < uint64(filled)`
  is checked before indexing into the per-batch arrays; mismatch
  between `min_complete` and reaped count is treated as ring
  corruption and root-fatal.
- **Probe verifies the opcode**, not just the base interface:
  `Probe()` submits one real `IORING_OP_STATX` SQE against
  `AT_FDCWD + "/"` and inspects `CQE.Res`. Pre-5.6 kernels with
  `io_uring_setup` but no `IORING_OP_STATX` opcode silently fall
  back instead of producing zero-byte accounting under what looks
  like a successful walk.
- **Cancellation**: checked BETWEEN batches, not mid-batch.
  Abandoning a batch in flight would race the kernel's writes
  against ring teardown. Matches Phase 4's "syscall-in-flight
  cannot be ctx-cancelled" carve-out.
- **`-L` target follow**: synchronous via `lxshared.StatAt`
  (symlinks typically < 5% of entries; batching the follow path
  would double the SQE-prep surface for marginal benefit).

#### Conformance

- N-walker cross-walker conformance: every fixture × every Phase 3
  13-combo produces byte-identical stable-subset JSON under stdlib,
  linux, AND uring (when -tags=uring is in play). The matrix grew
  from Phase 4's 16 × 13 × 1 (stdlib↔linux) to N-walker pairwise.
  Traversal-flags matrix (9 combos × 16 fixtures) also parametrized
  over all walkers.
- Cancellation under `uring` walker is goleak-clean and produces
  the same exit-2 + `(interrupted)` footer as the linux walker.
- Phase 4 cross-walker matrix is unchanged on no-tag builds; the
  uring extension is additive.

#### Build / test infrastructure

- `Makefile` gains `build-uring`, `test-uring`, `race-uring`,
  `vet-uring` targets parameterized by `URINGTAGS` (default
  "uring"). Bare targets remain tag-free.
- `.github/workflows/ci.yml`: linux runner now runs Build / Vet /
  Test / Race steps for the `-tags=uring` code path in addition to
  the no-tag baseline. Runtime probe-fail (pre-5.6 kernels,
  seccomp-blocked io_uring) is handled by `requireProbeOrSkip`, so
  CI never fails on policy mismatch — only on genuine regressions.
- `bench/walker_bench_uring_test.go`: opt-in benchmark
  (`-tags=benchwalk,uring`) for the M6 decision-gate evaluation.
  Probes for io_uring availability at entry; `b.Fatalf` on
  probe-fail rather than silently producing linux-fallback numbers.

#### Tracked performance goal (SPEC § 12)

The Phase 5 decision gate at M6 compares `dude --walker=uring`
against `dude --walker=linux` on the SPEC § 12 reference dataset
(~1M files / ~50k dirs / ~50 GiB) on a dedicated bench host.
Operator-run; numbers go into `bench/BENCHMARKS.md`.

- **Outcome A (ship; uring recommended for fanout-heavy trees):**
  `linux_wall / uring_wall ≥ 1.4` on warm cache.
- **Outcome B (kept but not recommended):** ratio < 1.4. The walker
  stays in-tree and behind `--io-uring`; CHANGELOG documents the
  outcome. The cross-walker conformance + correctness invariants
  above still hold regardless of which outcome lands.

The decision-gate outcome is set by the operator after running the
bench on the reference host; this CHANGELOG entry is the framework,
not the verdict.

### Phase 4 — Linux fast path (released)

#### Performance

- `internal/walk/linux`: Linux-only walker (`//go:build linux`) built on
  `unix.Getdents` (raw `linux_dirent64` parsing into a per-worker reusable
  64 KiB buffer) and `unix.Statx` with a minimal field mask
  (`STATX_TYPE | STATX_MODE | STATX_NLINK | STATX_INO | STATX_SIZE |
  STATX_BLOCKS`, equal to `STATX_BASIC_STATS|STATX_BLOCKS` minus
  times/uid/gid). Per-worker reusable `getdentsBuf` + `statxBuf` allocated
  once on `workerLoop` entry, reused across every directory the worker
  processes; no `sync.Pool`. Per-entry allocations are reduced relative
  to stdlib but not zero — `string(d_name)`, `unix.Statx`'s internal
  `BytePtrFromString(name)` wrapper allocation, and the amortized
  `[]model.Entry` slice grow all remain.
- Statx availability probe at `WalkRoot` start: a single
  `unix.Statx(AT_FDCWD, "/", 0, 0, &probe)` call fails-fast with
  `ENOSYS` on pre-4.11 kernels or under seccomp filtering, prompting
  the user to pass `--walker=stdlib`. EPERM is NOT treated as fatal
  (overloaded with filesystem permission errors).
- EINTR retry parity with stdlib: `unix.Open`, `unix.Statx`,
  `unix.Getdents` all retry EINTR transparently; the retry is
  `walkCtx`-aware in `openDirEINTR` and `readDirents` so a SIGINT
  doesn't loop back into the blocking syscall.
- Native-endian dirent parsing via `binary.NativeEndian` (Go 1.21+) so
  the parser works on `linux/ppc64` and `linux/s390x` alongside the
  more common `linux/amd64` / `linux/arm64`. `d_reclen % 8 != 0` is
  rejected (kernel pads to 8-byte alignment).
- Post-call `stx_mask` validation: `statAt` returns
  `errStatxIncomplete` when the kernel clears any of the required
  bits (TYPE/MODE/INO/SIZE/BLOCKS), routing the entry through the
  Other error counter instead of silently trusting zero-valued
  accounting fields.

#### CLI surface

- `--walker=auto|linux|stdlib` flag (default `auto`). `auto` selects
  `linux` on `runtime.GOOS == "linux"`, `stdlib` elsewhere. Explicit
  `--walker=linux` on a non-linux build exits 1 with
  `--walker=linux is only available on linux (this binary was built
  for <GOOS>)`. Invalid values exit 1 with
  `invalid --walker="<v>" (want: auto|linux|stdlib)`. Resolution
  fires at flag-validation time, before the reducer goroutine starts.
- `internal/walk/coord`: extracted from
  `internal/walk/stdlib/coordinator.go` so both walkers share one
  per-WalkRoot scheduler implementation. Behavior is byte-identical
  to the Phase 3 stdlib coordinator (same lock discipline, same
  in-flight invariant, same cancellation semantics).

#### Cross-walker conformance

- Walker interface widened to include the four `Set*Reporter`
  callback setters so the CLI wires either walker uniformly behind
  one dispatch.
- E2E cross-walker tests in `cmd/dude/e2e_test.go` (linux-only,
  `runtime.GOOS != "linux"` skip):
  - `TestE2E_WalkerConformance`: 16 fixtures × baseline `--json`
  - `TestE2E_WalkerConformanceCanonical`: SPEC § 11.3's canonical
    form (`--json --bytes --apparent-size --sort=name`)
  - `TestE2E_WalkerConformanceMatrix`: 16 × 13-combo matrix = 208
    cross-walker assertions (`testing.Short()` skip)
  - `TestE2E_WalkerConformanceTraversalFlags`: 16 × 5 combos
    (`-L`/`-l`/`-L+--shallow`/`-l+--shallow`/`-L+-l`) = 80 assertions
    (`testing.Short()` skip)
  - `TestE2E_WalkerLinuxBitIdentityRerun`: 10× rerun under
    `--walker=linux` for a non-trivial flag combo
  - `TestE2E_WalkerAutoDefault`: default walker is byte-identical to
    the explicitly-resolved walker on the current GOOS
  - `TestE2E_WalkerInvalidExits1`: subprocess: `--walker=foo` exits
    1 with the documented error
- `TestE2E_TenXRerunBitIdentity` now parameterizes over both
  `--walker=linux` AND `--walker=stdlib` on linux (was: default
  walker only).

#### Edge coverage

- `internal/walk/linux/walker_edge_test.go`: 14 fixture-based and
  seam-based tests covering `chmod 0` EACCES (skipped under root),
  ENOENT race via `statAtFn` seam, malformed-dirent via
  `readDirentsFn` seam, hardlinks across subdirs, `-L` broken
  symlink, `-L` self-loop / transitive cycle, `-L` symlink-to-FIFO
  apparent-mode bytes, `--exclude` with `stdlib.CompileExclude`,
  long names, FIFO classification, `-x` cross-device dir / non-dir
  retention, and `-L -x` post-resolution recheck.

#### Build / dependency

- New dependency: `golang.org/x/sys v0.45.0` (BSD-3-Clause).
- `bench/walker_bench_test.go` behind `//go:build linux && benchwalk`:
  opt-in throughput benchmarks. `go test -tags=benchwalk -bench=BenchmarkWalker
  ./bench/...` measures the two walkers head-to-head against a generated
  synthetic tree (NOT against `du -sh` — SPEC § 12's tracked goal vs `du`
  is an operator-run measurement on a dedicated bench host with a
  1M-file reference dataset). Smoke run on 10k-file / 500-dir fixture
  on a dev box: linux walker ~2.2× faster than stdlib, with about 25%
  fewer allocations per WalkRoot (45k vs 60k). NOT run by CI (the
  benchwalk tag means `go test ./bench/...` matches no packages without
  `-tags=benchwalk`).
- Macos / non-linux builds still compile cleanly (`GOOS=darwin go
  build ./...`); the linux walker is not imported on non-linux
  thanks to the `cmd/dude/walker_linux.go` / `walker_other.go`
  build-tag split.

### Phase 3 — Tree view & histograms (released)

#### CLI surface

- `--tree`: indented hierarchical output matching SPEC § 9.2. Each operand
  renders as a sized row; descendants under it use `├── ` / `└── ` branch
  glyphs with `│   ` / spaces continuation prefix. Non-directory operands
  render as a single leaf row (mirrors flat-mode special case).
- `--depth N`: tree depth bound (default 3). `--depth=0` renders only the
  operand row per operand. Validation: must be ≥ 0 (else exit 1); error if
  explicitly set without `--tree`. `--tree --shallow` is allowed; each row
  shows `OwnBytes` (dir self-bytes + directly-owned leaf bytes) — no rollup.
- `--bars`: 6-glyph Unicode size bars between SIZE and PATH (per-section
  scaling; operand row in tree mode renders as full bar when non-zero).
  Bars use `math/bits.Mul64`/`Div64` for overflow safety up to math.MaxInt64.
  JSON output unchanged.
- `--histo=size|ext|tree|all`: repeatable. Each enabled accumulator emits a
  block below the main flat/tree output (size → ext → tree order). Counts
  formatted with thousands grouping (`1,204,332`) per SPEC § 9.3.
  - `size`: 9 right-exclusive byte buckets (`<1 KiB`, `1–10 KiB`, …, `≥10 GiB`).
  - `ext`: lowercased extension, dot-stripped, truncated to **last 8 runes**
    (rune-safe; ASCII control chars stripped to prevent terminal injection
    from pathological filenames). Top-20 in text; full list in JSON.
  - `tree`: depth (clamped to 63) + fanout buckets (`0`, `1-9`, `10-99`,
    `≥100`; SPEC § 9.3 explicitly defines `≥100` as the "trouble spot" row).

#### Reducer

- New `DirNode.Depth` field, populated at Phase A creation time from
  `DirBatch.Depth`. Powers `--tree` rendering and the shallow histogram gate.
- New `ReducerOptions.Histo *histo.Set` + `Result.Histo` (same pointer).
  Phase B.2 leaf hook gated on `Leaf.Files > 0` (owner under default dedup,
  every sighting under `-l`); under `--shallow`, gate tightens to
  `Parent.Depth == 0` (operand-root direct children only). This preserves
  `Σ size.count == totals.files` across all four (`-l` × `--shallow`)
  combinations.
- New `phaseBHistoTree` pass runs BETWEEN `computeAttributedTo` and
  `dirInodes`/`leafInodes` drop + `pruneLeaves` so dir-owner selection and
  fanout (`len(Children) + len(Leaves)`) are both correct. Tree histogram is
  NOT shallow-gated — describes the walked directory shape.
- Leaf retention extended: `RenderDepth = max(1, opts.depth)` under `--tree`
  (NOT `+1` — pruneLeaves drops at `depth >= RenderDepth`; leaves at displayed
  depth N hang off dir-depth N-1, so RenderDepth=N is sufficient).

#### Renderer

- `internal/render/tree.go`: depth-bounded tree renderer. Column order
  matches SPEC § 9.2: `<prefix>SIZE [BAR] NAME`. Per-node bar scaling;
  operand row special-cased (full bar when Bytes>0).
- `internal/render/bars.go`: `Bar(n, scaleMax)` with overflow-safe arithmetic
  (math/bits.Mul64+Div64); `FullBar`, `LightBar`, `PadBar` helpers.
- `internal/render/histo.go`: block renderer for size/ext/tree.
  20-glyph bars on size buckets; top-20 ext truncation (JSON full).
  Counts use thousands-grouped `formatGrouped` helper.
- `internal/render/json.go`: top-level `histograms` field added with
  `omitempty`. Bucket names use ASCII (`"<1 KiB"`, `"100+"`) — the text
  renderer's en-dash and `≥` glyphs are intentionally divergent for human
  display vs machine portability. Schema stays at v1.

#### Test fixture / oracle

- `OracleOpts` struct + `Oracle.PredictWithHisto(operands, opts)` parallels
  the existing `Predict(operands, mode)` signature; `ExpectedScenario.Histo`
  field added. Backward-compatible: plain `Predict` still returns
  `Histo == nil`. Independent reimplementation of the reducer's histogram
  updates — same intentional duplication pattern as Phase 1/2 oracle.
- Comprehensive round-trip matrix: 4 fixtures × 4 dedup-combos × 4
  histogram subsets = 64 subtests asserting `Size.Counts/Bytes`,
  `Ext.Stats[k]`, `Tree.DepthCounts/FanoutBuckets` agree between oracle
  and reducer.

#### Tests added

- `internal/histo/histo_test.go`: bucket boundaries, ext extraction
  (including rune-safe last-8 truncation, control-char stripping,
  multi-byte UTF-8 safety), fanout/depth bucketing, nil-safe Add* /
  Enabled.
- `internal/render/bars_test.go`: ratio math, BarWidth invariants,
  `math.MaxInt64` overflow safety, PadBar padding/truncation.
- `internal/render/tree_test.go`: header + divider, depth=0 operand-only,
  branch prefix `<prefix>SIZE NAME` column order, per-node bars, non-dir
  operand single-row, depth-beyond-tree stability, top-N truncation,
  `stripElapsed` regex helper.
- `internal/render/histo_test.go`: `formatGrouped` boundaries,
  multi-block rendering, nil-safe Histograms, control-char defense-in-depth.
- `internal/render/json_test.go`: `FuzzJSONRender` extended to populate
  `*histo.Set` via fuzz bit (covers the new histograms field).
- `internal/reduce/reducer_test.go`: 6 new tests covering size/ext/tree
  accumulators, shallow gate, count-links, count-conservation.
- `internal/testfix/fixture_test.go`: TestPredictWithHistoSize,
  TestPredictWithHistoCountConservation, TestPredictBackwardCompat, and
  the 64-subtest TestPredictWithHistoRoundTripMatrix.
- `cmd/dude/main_test.go`: 12+ new tests for tree column order, tree
  validation (--depth without --tree, negative depth), tree+shallow
  smoke, JSON ignores --tree, histogram flag parsing/dispatch/JSON
  field presence/absence/count-conservation, full-output golden,
  bars in tree mode, leaf-as-operand single row.
- `cmd/dude/e2e_test.go`: TestE2E_HistogramOracleRoundTrip subprocess
  test cross-checking JSON histograms against `PredictWithHisto` across
  HardlinkAcrossDirs default + -l and OverlappingDirOperands --shallow.
- Bit-identity matrix extended to 13 orthogonal combos: Phase 1 (4) +
  Phase 2 (6, with `--sort=name --reverse`) + Phase 3 (`--bars`,
  `--tree --depth=3`, `--histo=all`). 16 fixtures × 13 combos × 10 reruns
  = 2,080 invocations.

### Phase 2 — Ergonomics & du-flag parity (released)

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
