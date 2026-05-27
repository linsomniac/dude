# Changelog

## [Unreleased]

### Phase 1 — MVP walker, two-phase reducer, exact-testable output (in progress)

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
