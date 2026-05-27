# Phase 5 — Stretch: `io_uring` batched `statx`

> **Purpose:** Phase 4 shipped a Linux-only walker (`internal/walk/linux`) that reads raw `linux_dirent64` records via `unix.Getdents` and per-entry metadata via `unix.Statx` with a minimal field mask. Each `Statx` is one synchronous syscall per entry. Phase 5 is the **batched-statx milestone**: a third walker (`internal/walk/uring`, `//go:build linux && uring`) that submits a batch of `IORING_OP_STATX` SQEs per directory and reaps the CQEs in one `io_uring_enter` round-trip. The per-entry critical path becomes "submit-once-per-dir + classify-CQE" instead of "syscall-per-entry," cutting kernel/userspace mode switches by an order of magnitude on fanout-heavy directories.
> **Reference:** [SPEC.md § 13](./SPEC.md) Phase 5 row, plus § 6.3 ("Walker implementations" — `uring (internal/walk/uring, //go:build linux && uring, Phase 5): batched statx via io_uring`), § 5 (the SPEC-declared `--io-uring` boolean flag), § 12 (tracked perf goals: ~5–8× warm cache, ~2–3× cold cache), § 14 (`Optional io_uring | TBD (e.g. github.com/iceber/iouring-go) | 5, build-tagged`), § 13 Phase 5 deliverables (`runtime detection with silent fallback`, `opt-in via --io-uring`).
> **Definition of Done:** see § 6 below.
> **Decision gate:** SPEC § 13 Phase 5 closes with "≥ 8× speedup or a documented decision to drop the path." Milestone 6 below is the canonical decision gate — it runs the bench on the SPEC § 12 reference dataset, then either (a) ships the walker behind `--io-uring` as documented, or (b) leaves the `internal/walk/uring` package in-tree but documents in CHANGELOG that we didn't meet the tracked goal and that `--io-uring` is "available but not recommended." Either outcome counts as Phase 5 done; ripping the package out is a follow-up clean-up, not part of Phase 5.
> **Codex review (initial draft → applied fixes):** the first draft of this document drew six codex findings (4 HIGH, 2 MEDIUM). All addressed in-line in the current revision: (1) HIGH — heap-allocated kernel-shared buffers with stable addresses under non-moving GC; safe without `runtime.Pinner` because `SubmitStatxBatch` is blocking, so the kernel never holds async pointers after the syscall returns (see § 1 "Buffer lifetime and pinning"); (2) HIGH — `Probe()` verifies BOTH `io_uring_setup` AND the `IORING_OP_STATX` opcode by submitting one real statx SQE and inspecting `CQE.Res` (see § 1 "Runtime kernel probe" and § 4.7); (3) HIGH — per-CQE `ValidateStatxMask` check on every successful CQE before classification, mirroring the linux walker's synchronous check (see § 1 "Per-CQE statx mask validation" and § 4.10 pseudocode); (4) HIGH — cancellation is checked BETWEEN batches, not mid-batch, matching Phase 4's "syscall-in-flight cannot be ctx-cancelled" carve-out (see § 1 "Cancellation under uring walker"); (5) MEDIUM — `internal/iouring` defines its own ABI structs (`IoUringParams`, `IoUringSqe`, `IoUringCqe`, `IoSqringOffsets`, `IoCqringOffsets`) and opcode/flag/offset constants because `golang.org/x/sys v0.45.0` exports only the syscall numbers; syscalls invoked via `unix.Syscall6` (see § 1 "internal/iouring package" and § 4.4); (6) MEDIUM — `ParseDirents` redesigned in M1 to return `(records, bytesConsumed, err)` so the uring walker can resume parsing within a single getdents buffer across multiple 256-entry batches; yield-false now returns nil error instead of `io.EOF` (see § 1 "ParseDirents API redesign" and § 4.1, § 4.2, M1 of § 5).

---

## 1. Scope

In scope (Phase 5 must ship all of these):

- **`internal/iouring` package** (`//go:build linux && uring`) — a minimal Go wrapper around the Linux `io_uring` syscalls (`io_uring_setup(2)`, `io_uring_enter(2)`) and the SQ/CQ ring `mmap`s. Surfaces three operations: ring lifecycle (`New`, `Close`), submitting a *batch* of `IORING_OP_STATX` requests (`SubmitStatxBatch`), and reaping completions (`ReapCompletions`). The wrapper is intentionally narrow — we do not expose general SQE preparation, fixed files, polling mode, multi-shot ops, or any operation other than `IORING_OP_STATX`. The contract is sufficient for the Phase 5 walker; widening it is out of scope. **No third-party dep**: built directly on `golang.org/x/sys/unix`'s syscall-number constants (`SYS_IO_URING_SETUP` / `SYS_IO_URING_ENTER`, both present in the Phase 4-pinned `x/sys v0.45.0`). **The package defines its own ABI types and opcode/flag constants** — `x/sys` v0.45.0 does NOT export `IoUringParams`, `IoUringSetup`, `IoUringEnter`, `IORING_*` constants, or the SQE/CQE struct types. We mirror the ABI from `<linux/io_uring.h>` (kernel 5.6 baseline, stable since): `IoUringParams`, `IoUringSqOffsets`, `IoUringCqOffsets`, `IoUringSqe`, `IoUringCqe`, opcode constants (`IORING_OP_STATX`), enter-flag constants (`IORING_ENTER_GETEVENTS`), mmap-offset constants (`IORING_OFF_SQ_RING`, `IORING_OFF_CQ_RING`, `IORING_OFF_SQES`). Syscalls are invoked via `unix.Syscall6(unix.SYS_IO_URING_SETUP, ...)` and `unix.Syscall6(unix.SYS_IO_URING_ENTER, ...)`. The Linux io_uring ABI has been stable since kernel 5.4 (only additive changes), so defining the structs ourselves is no more brittle than depending on a third-party wrapper.
- **`internal/walk/uring` package** (`//go:build linux && uring`) — a sibling implementation of the `walk.Walker` interface. Same callback contract as `linux.Walker` (`SetPermReporter`, `SetVerboseLogger`, `SetBrokenSymlinkReporter`, `SetCycleReporter`). Same per-job pipeline (SPEC § 6.2 steps 1–6). Same error classification. The **only** functional difference vs the linux walker is *how* the per-entry stats are obtained: instead of one synchronous `unix.Statx` per dirent, we collect all the dirents from one `unix.Getdents` chunk into a small per-worker batch, prepare an SQE per dirent, submit the batch with one `io_uring_enter`, then walk the CQEs and route each entry through the same classification logic the linux walker uses. `getdents` itself stays synchronous (per SPEC § 13 Phase 5: "Batched `statx` submission" — getdents batching is not part of the milestone; see § 7 for why).
- **`internal/walk/lxshared` package** (`//go:build linux`) — extract the pure-function helpers currently duplicated in `internal/walk/linux` so the uring walker can call them without duplicating a third copy. Scope of extraction: `parseDirents` (with API redesign — see next bullet), the `dirent` struct, `getdentsBufSize`, `direntPrefixSize`, `statxMask`, `requiredStatxFields`, `errStatxIncomplete`, **`validateStatxMask`** (extracted from the existing `internal/walk/linux/statx.go`; the uring walker needs to call this on every successful CQE — see § 1's "per-CQE statx mask validation" bullet), `statAt` (synchronous statx wrapper with EINTR retry — uring walker still needs it for the `-L` target-follow path), `statInfo`, `statxMode`, the `statxFileInfo` adapter, and the pure helpers `classifyKind`, `buildEntry`, `entryBytes`, `dirBytes`, `isPermDenied`, `isNotFound`, `isCycle`, `emitBrokenSymlinkErr`, `openDirEINTR`. Walker-receiver methods (`handleOpenErr`, `handleReaddirErr`, `classifyMetadataErr`, `pushSubdirs`, `sendBatch`) stay per-walker because they thread per-walker callback fields (`perm`, `verbose`, `brokenSym`, `cycleLog`) and per-walker state — but they can be reduced to thin shims around the shared helpers. The migration is **byte-identical at the binary level** — the linux walker's behavior is unchanged before and after M1; the Phase 4 cross-walker matrix catches any regression.
- **`ParseDirents` API redesign for batched consumption** — Phase 4's `parseDirents(buf, n, yield)` returns `(records int, error)`, signals "yield asked to stop" via `io.EOF`, and gives the caller NO way to know how many bytes of `buf` were consumed before the stop. The uring walker needs to stop at a batch boundary (when 256 dirents have been collected), inspect the consumed offset, then resume parsing from there on the next batch iteration. M1 redesigns the signature to: `ParseDirents(buf []byte, n int, yield func(d Dirent) bool) (records int, bytesConsumed int, err error)` — `bytesConsumed` is the offset into `buf` immediately after the last yielded record (or after the last `.`/`..` filter); on yield-false, the parser returns `(records, bytesConsumed, nil)` (NO more `io.EOF` sentinel for caller-requested stop — `io.EOF` was always a misuse of the sentinel since "the caller wanted to stop" is not an end-of-input condition). The linux-walker callsites in M1 update from `_, perr := parseDirents(...)` to `_, _, perr := lxshared.ParseDirents(...)` and drop the `!errors.Is(perr, io.EOF)` clause (perr is now always nil on yield-false). The uring walker captures a closure-local `batchFull bool` flag — set by its yield callback when the per-batch dirent count reaches `statxBatchSize` — and reads it after `ParseDirents` returns to distinguish "batch full, resume next round" from "ctx cancelled, abandon job." New tests in M1 cover: (a) calling `ParseDirents` twice on `buf` → `buf[bytesConsumed:]` to consume one buffer in multiple batches; (b) yield-false with non-zero records returns `bytesConsumed > 0` pointing at the right offset; (c) malformed dirent in the middle of the buffer returns the bytes-up-to-the-malformed-record + the error.
- **Batched `IORING_OP_STATX`** — Per-dirent: one SQE with `mask = statxMask` (the same minimal field set Phase 4's linux walker uses; SPEC § 6.3 / PHASE_4.md § 4.4); `flags = AT_STATX_SYNC_AS_STAT | AT_SYMLINK_NOFOLLOW` by default; `dirfd` + `path = d_name` (relative-to-dirfd, same as linux walker's `unix.Statx(dirfd, name, ...)`). Batch size cap is `statxBatchSize = 256` entries (§ 4.4 derives the choice). The walker's per-job loop collects up to `statxBatchSize` dirents from `ParseDirents` (M1's redesigned batched API — see § 4.1 and § 4.10), prepares them all, submits with `SubmitStatxBatch`, reaps all completions, then classifies. On end-of-directory with a partial batch, the partial batch is submitted as the last batch (no minimum-size threshold).
- **Per-CQE statx mask validation** — For every CQE with `Res == 0` (successful statx), the walker MUST verify `out.Mask & lxshared.RequiredStatxFields == lxshared.RequiredStatxFields` before classifying or accumulating. This is the same post-call check the Phase 4 linux walker performs via `lxshared.ValidateStatxMask` (extracted in M1 from `internal/walk/linux/statx.go`'s existing `validateStatxMask` helper). If the kernel cleared bits we depend on (`STATX_TYPE` / `STATX_MODE` / `STATX_INO` / `STATX_SIZE` / `STATX_BLOCKS`) — possible on unusual filesystems — the walker maps this to `lxshared.ErrStatxIncomplete` and routes through `classifyMetadataErr` (default branch → `runningErrs.Other++`), exactly as the linux walker does. **A successful CQE without mask validation is NOT safe to use for accounting**; cross-walker bit-identity depends on this.
- **Per-worker io_uring instance** — Each worker owns one `*iouring.Ring` created on `workerLoop` entry and closed via `defer ring.Close()` on exit. Ring depth is `statxBatchSize` (256). Ring lifecycle spans one `WalkRoot` call. No cross-worker sharing, no `sync.Pool`. The per-worker reusable buffers from Phase 4 (`getdentsBuf`, `statxBuf`) still apply, plus three new per-worker buffer sets the kernel reads/writes asynchronously: a `statxOut` slice (length `statxBatchSize`, element type `unix.Statx_t`) the kernel fills; a `pathBufs` slice of `[unix.NAME_MAX + 1]byte` path arenas the kernel reads at execute time; and a `reqBuf` slice of SQE-preparation records. Total per-worker working set: ~130 KiB on top of Phase 4's 64 KiB getdents buffer.
- **Buffer lifetime and pinning** — The kernel reads `pathBufs[i]` and writes `statxOut[i]` at SQE execute time, which is AFTER `io_uring_enter` returns from the userspace side… but Phase 5's `SubmitStatxBatch` is **blocking** (see the cancellation bullet below): it waits for all submitted SQEs to complete before returning, so the "kernel has stale pointers into our memory" window is bounded by the syscall's duration. Two requirements follow: (1) the buffers MUST be heap-allocated, not goroutine-stack-allocated. Goroutine stacks can be relocated during stack growth, which would invalidate the pointers the kernel holds. We force heap allocation by constructing via `make([]T, N)` rather than declaring local-variable arrays — escape analysis already routes addresses-of-make-slice-elements to the heap, but we don't rely on that; the M2 implementation asserts heap residence in a test. (2) The buffers MUST stay reachable for the entire ring lifetime (one `WalkRoot` call); they are held by the `Walker` struct via per-worker fields OR captured in `workerLoop`'s closure scope until the `defer ring.Close()` runs. Because the Go GC is non-moving for heap objects, a reachable heap address is stable — no `runtime.Pinner` needed. If a future Phase 5 patch makes `SubmitStatxBatch` non-blocking (i.e. submit-now, reap-later in separate calls), the buffer lifetime contract has to be revisited and `runtime.Pinner` MUST be introduced to cover the gap where the kernel might still be writing into buffers after the submitting goroutine has moved on. Phase 5 explicitly does NOT go down that path.
- **Runtime kernel probe with silent fallback** — At `WalkRoot` start (before any worker is spawned), the walker calls `iouring.Probe()`. `Probe()` MUST verify BOTH (a) `io_uring_setup` itself works (the base interface is available — not ENOSYS, not EPERM under seccomp) AND (b) `IORING_OP_STATX` is supported by this kernel (the *opcode* could be missing on a kernel that's older than 5.6 but still supports `io_uring_setup`). The op-availability check submits one real `IORING_OP_STATX` SQE against `AT_FDCWD + "/"` with `mask=0`, reaps the CQE, and inspects `cqe.Res`: success (`Res == 0`) means the opcode works; `-EINVAL` or `-EOPNOTSUPP` means the opcode is unsupported (Probe returns `false`); other `Res < 0` values surface the kernel's error and Probe returns `false` (treat as unavailable rather than partially-available). If the probe fails for any reason, the walker silently delegates to `linux.Walker` for the remainder of `WalkRoot`. The fallback emits one `verbose` log entry per `WalkRoot` (NOT per worker, NOT per dir) so the operator sees "uring unavailable; falling back to linux walker" exactly once. This matches SPEC § 13 Phase 5's "runtime detection with silent fallback." **Crucially, an unsupported-op kernel must NOT be allowed to reach `processJob` and route every CQE-error to per-entry `Other++` counters** — that would silently produce zero-byte accounting under what looks like a successful walk; the probe is the gate that prevents this. Build-time absence (`-tags=uring` not set) is a *different* failure mode — see the next bullet.
- **Build-tag gating** — `internal/iouring/*.go` and `internal/walk/uring/*.go` are gated `//go:build linux && uring`. Without the `uring` tag, the binary still builds but the uring backend is absent. The CLI registers `--io-uring` and `--walker=uring` regardless of the tag (so `--help` always lists them), but selecting either on a binary built without the tag exits 1 at flag-validation time with `--io-uring is not built into this binary (rebuild with -tags=uring)`. Build-time absence is **explicit**, not silent — silent fallback is reserved for the runtime kernel probe.
- **`--io-uring` CLI flag** — Boolean, default `false`. Phase 5 adds it. When `--io-uring` is set, the walker dispatch picks `uring` instead of whatever `--walker` resolved to. SPEC § 5 lists `--io-uring` as the Phase 5 flag; Phase 5 honors it as the canonical opt-in. A combination of `--walker=stdlib --io-uring` exits 1 at validation time with `--io-uring requires the linux/uring walker, not --walker=stdlib`. The combination of `--walker=linux --io-uring` is equivalent to `--walker=uring` (the user asked for the linux family with the uring optimization). The combination `--walker=auto --io-uring` resolves to `uring` on linux and exits 1 elsewhere with `--io-uring is only available on linux`.
- **`--walker=uring` extension** — Phase 4 introduced `--walker=auto|linux|stdlib`. Phase 5 widens this to `--walker=auto|linux|stdlib|uring`. `--walker=uring` is equivalent to `--io-uring`. Resolution: `auto` does NOT pick `uring` by default — the user must opt in explicitly via `--io-uring` or `--walker=uring`. `auto` stays at `linux` on linux (Phase 4 behavior) — uring is too operator-sensitive (CAP_SYS_NICE? seccomp policy? kernel >= 5.6?) to be the default. The `--io-uring` flag and `--walker=uring` are aliases; passing both is allowed (idempotent). `--walker=uring` on non-linux or on a binary built without the tag exits 1 with the same error as `--io-uring`.
- **`cmd/dude/walker_uring.go` / `walker_uring_disabled.go` pair** — `//go:build linux && uring` and `//go:build !linux || !uring`. Both expose `newUringWalker() walk.Walker` and `uringWalkerAvailable() bool`. On linux-with-tag the constructor returns `uring.NewWalker(linux.NewWalker())` (the uring walker takes the linux walker as its fallback target); on non-linux-or-no-tag it returns `nil` and `uringWalkerAvailable()` returns `false`. The CLI's `resolveWalker` rejects `--io-uring` / `--walker=uring` at flag-validation time on non-uring builds with a typed error. Keeps the `internal/walk/uring` import out of non-uring builds entirely.
- **Cross-walker conformance** — For every Phase 1+2+3 fixture, `dude --walker=stdlib --json`, `dude --walker=linux --json`, and `dude --walker=uring --json` produce **byte-identical stable-subset JSON** (post-`render.StripVolatile`). Tested across the **full Phase 3 13-combo bit-identity matrix** under each walker independently and pairwise. The number of cross-walker assertions grows from Phase 4's 16 × 13 × 1 = 208 pairs (linux vs stdlib) to 16 × 13 × 3 = 624 pairs (3 walker pairs: linux↔stdlib, linux↔uring, uring↔stdlib). Run under the `uring` build tag on the linux CI runner only; the non-uring CI runner exercises only `stdlib` and `linux` per Phase 4.
- **Phase 4 traversal-flags matrix extension** — `TestE2E_WalkerConformanceTraversalFlags` (Phase 4 M6) currently runs 9 traversal combos × 16 fixtures × (2 walker pairs) = 144 cross-walker assertions. Phase 5 extends this to 9 × 16 × 3 = 432 assertions (3 walker pairs). The Phase 4 test parametrization already supports adding walkers; the extension is mechanical.
- **Cancellation under `uring` walker** — SIGINT mid-walk → exit 2 + `(interrupted)` footer + goleak clean. The uring walker MUST use the same `walkCtx`-derive + `select { case sink <- batch: case <-walkCtx.Done(): }` send pattern. **Cancellation is checked BETWEEN batches**, not mid-batch. `SubmitStatxBatch` is a blocking call (submit + wait for all completions in one `io_uring_enter(toSubmit=N, minComplete=N, flags=IORING_ENTER_GETEVENTS)` syscall); the worker does not return from it until every submitted SQE has a matching CQE in the ring. This matches Phase 4's existing carve-out (`SPEC § 7 "a syscall already in the kernel cannot be ctx-cancelled"`): a worker blocked in `io_uring_enter` waits for the batch to drain, then checks `walkCtx.Err()` before submitting the next batch. The batch is bounded at 256 entries and on warm-cache local SSD completes in single-digit milliseconds, so the cancellation latency cost is acceptable. **We do NOT abandon in-flight SQEs** — abandoning would race the kernel's asynchronous writes into our buffers against userspace teardown of the ring (a UAF on the `statxOut` / `pathBufs` memory). The worker's `defer ring.Close()` runs only AFTER the worker's blocking submit-and-wait has returned, when the kernel has no more references to our buffers.
- **Error path parity** — Every error class (root EACCES, root ENOENT, root other I/O, non-root EACCES open, non-root mid-readdir EACCES, ENOENT race, broken `-L` symlink, `-L` cycle, malformed dirent) produces the same `DirBatch` shape and same error counts under uring as under stdlib and linux. Per-CQE errors (statx returned `-EACCES`, `-ENOENT`, etc., in the CQE's `res` field) are routed through the *same* `classifyMetadataErr` helper the linux walker uses — the CQE adapter is in `internal/walk/uring/walker.go` only.
- **`-L` / `-x` / `-l` semantics** — Identical to linux walker. `-L` target follow does a *second* statx with `flags = AT_STATX_SYNC_AS_STAT` (no `AT_SYMLINK_NOFOLLOW`); the uring walker performs the follow-call **synchronously** (via `lxshared.statAt`) rather than batching it, because the symlink fraction is typically <5% and a batched follow path would double the SQE preparation surface for marginal benefit. `-x` filters directories whose resolved `dev != rootDev`; `-l` is a reducer concern (walker emits raw entries either way).
- **Benchmark harness extension** — `bench/walker_bench_test.go` (Phase 4 M5) gains a `BenchmarkWalkerUring` mirroring `BenchmarkWalkerStdlib` / `BenchmarkWalkerLinux`. Recorded numbers go into `bench/BENCHMARKS.md` (created in M6 if it doesn't exist yet — Phase 4 left this as an informal artifact). The bench harness is build-tagged `//go:build linux && benchwalk && uring`; without all three tags, the uring benchmark is absent. CI doesn't run benchmarks.
- **Decision gate at M6** — After M5 conformance is locked in, M6 runs the bench harness on the SPEC § 12 reference dataset (~1M files in ~50k dirs, ~50 GiB, on a dedicated bench host — the operator runs this, not CI). Recorded comparison: `du -sh`, `dude --walker=linux`, `dude --walker=uring`. Two outcomes:
  - **Outcome A (ship):** `uring` is ≥ 1.4× faster than `linux` on the warm-cache reference dataset (the SPEC § 12 tracked-goal delta between Phase 4 and Phase 5 is ~5÷3 = 1.7×; we accept ≥ 1.4× as "the win is real, not measurement noise"). CHANGELOG documents the win; `--io-uring` is recommended in the help text for fanout-heavy trees.
  - **Outcome B (drop quietly):** `uring` is < 1.4× faster than `linux`, or worse, slower. CHANGELOG documents the outcome explicitly: "Phase 5 shipped the `internal/walk/uring` walker but did not meet the SPEC § 12 tracked goal. `--io-uring` remains available for experimentation but is not recommended." The package stays in-tree (rip-out is a follow-up, not a Phase 5 task).
- **CHANGELOG entry** for Phase 5 — released or in-progress per M6, documenting Outcome A or B.

Out of scope (Phase 6+ or never):

- **Batched `IORING_OP_GETDENTS`** — `io_uring` does support `IORING_OP_GETDENTS` (added in kernel 6.0), but the kernel doesn't gain meaningful parallelism by queuing multiple `getdents` calls against the same dirfd (they serialize on the inode lock). Batching getdents across *different* dirfds would help, but that requires a per-WalkRoot redesign of the coordinator to expose multiple open dirfds at once — well outside the Phase 5 scope. Stay synchronous; revisit in a later phase if profiling shows getdents on the critical path.
- **`IORING_REGISTER_FILES` / fixed file table** — Optional optimization that pins fds in a kernel-side table to avoid the fd-lookup overhead per SQE. Premature for a walker where the fd-lookup cost is negligible compared to the statx work. Revisit if profiling demands.
- **`IORING_OP_OPENAT` batching** — Directory opens are amortized over many entries; one open per dir is not the bottleneck. Skip.
- **Polled mode (`IORING_SETUP_IOPOLL`, `IORING_SETUP_SQPOLL`)** — Polled io_uring needs `CAP_SYS_NICE` and busy-loops a kernel thread; wildly inappropriate for a one-shot CLI tool that runs for seconds.
- **Multi-shot SQEs** — `IORING_OP_STATX` is single-shot anyway.
- **Adapting the reducer / aggregator** — Phase 5 is a walker-only milestone. The reducer (Phase 1/2/3) does not change. JSON output schema does not change. CLI surface gains `--io-uring` and `uring` as a `--walker` value; nothing else.
- **macOS / Windows fast path** — Out of scope; SPEC § 1 keeps non-linux at stdlib.
- **Third-party io_uring library** — SPEC § 14 lists `github.com/iceber/iouring-go` as a candidate dep marked "TBD." Phase 5 decides against it: a minimal `internal/iouring` package built directly on `golang.org/x/sys/unix` (already a Phase 4 dep) is ~400 LOC of focused code, doesn't risk a dep we'd have to vendor or migrate off, and matches the rest of the codebase's preference for stdlib-first (SPEC § 14 "Keep the runtime dep list small"). If `internal/iouring` exceeds 600 LOC, M2 may pivot to a third-party dep — this is a documented escape hatch.
- **Replacing the Phase 4 `linux` walker** — Phase 5 is an *additional* walker, not a replacement. The linux walker remains the default on linux; `--io-uring` is opt-in.
- **`IORING_OP_STATX` with `AT_STATX_DONT_SYNC`** — The mask flag corresponding to "don't force a metadata flush" is `AT_STATX_DONT_SYNC`. Using it would skew accounting on recently-mutated entries (we'd see pre-flush sizes). Phase 5 keeps `AT_STATX_SYNC_AS_STAT` for exact parity with the linux walker.
- **Restoring `-h, --human` shorthand.** Phase 1–4 carry-forward continues; no user demand.

This file stays in-tree permanently as a historical record of the Phase 5 plan and the decision-gate outcome.

---

## 2. Repo bootstrap

`/home/sean/aix/dude` is on `master` with Phase 4's final commit (`f7067f3` "Phase 4 M6 fixup: codex review fixes"). Phase 5 work may happen on `master` (small commits) or on a feature branch — operator's call.

Verify before starting:

```sh
cd /home/sean/aix/dude
git status                  # clean working tree
git log --oneline -3        # expect: f7067f3, 055fcb8, 1efbcca (Phase 4 M5/M6)
go build ./...              # green (default tags: no uring)
go build -tags=uring ./...  # green (uring backend now compiled in)
make build fmt-check tidy-check vet test race lint   # green
./dude --version            # works
./dude /tmp                 # produces real output
./dude --walker=linux --json /tmp | head -c 200      # Phase 4 sanity
```

Each milestone (§ 5) is one commit; `make build fmt-check tidy-check vet test race lint` must pass at every milestone boundary. **From M2 onward, all build/test invocations are run twice**: once with the default tag set (no `uring`) and once with `-tags=uring`. The `Makefile`'s `test` / `race` / `vet` targets gain a `URINGTAGS` variable (default empty); CI parametrizes the run.

**No new runtime dependencies.** The `internal/iouring` package is built on `golang.org/x/sys/unix` (added in Phase 4). The Phase 2/3/4 dep set (`cobra`, `doublestar/v4`, `progressbar/v3`, `goleak`, `x/sys`) is unchanged.

**Kernel version requirement.** `IORING_OP_STATX` is available from kernel 5.6 (released Mar 2020). The runtime probe (`iouring.Probe()`) returns `false` on older kernels, and the walker falls back to linux. CI runners (Ubuntu 24.04+) are well past this threshold. SPEC § 12 documents the cold-cache tracked goal (~2–3× vs `du`), which assumes a kernel that supports the op.

---

## 3. Directory layout (additions / changes)

```
.
├── PHASE_5.md                       ← this file (new)
├── CHANGELOG.md                     ← updated in M6
├── bench/
│   ├── walker_bench_test.go         ← extended in M5 (BenchmarkWalkerUring)
│   └── BENCHMARKS.md                ← created in M6 (recorded bench numbers)
└── internal/
    ├── walk/
    │   ├── doc.go                   ← updated (mentions uring + lxshared)
    │   ├── walker.go                ← unchanged
    │   ├── coord/                   ← unchanged from Phase 4
    │   ├── stdlib/                  ← unchanged from Phase 4
    │   ├── lxshared/                ← NEW PACKAGE (M1, //go:build linux)
    │   │   ├── doc.go               ← new — package overview
    │   │   ├── dirent.go            ← new — moved from linux/getdents.go (parser, buf size, dirent type)
    │   │   ├── statx.go             ← new — moved from linux/statx.go (mask, statAt, statxFileInfo, statxMode)
    │   │   ├── classify.go          ← new — moved from linux/walker.go (pure-fn helpers)
    │   │   └── *_test.go            ← moved from linux/ tests for the moved functions
    │   ├── linux/                   ← Phase 4 package; minor updates in M1
    │   │   ├── (file list unchanged) — imports lxshared; getdents.go / statx.go / walker.go thin out
    │   │   └── ...
    │   └── uring/                   ← NEW PACKAGE (M3, //go:build linux && uring)
    │       ├── doc.go               ← new — package overview + build-tag
    │       ├── walker.go            ← new — Walker struct, NewWalker, WalkRoot, processJob, batched-statx loop
    │       └── walker_test.go       ← new — unit-level + small-tree conformance (M3) + edge cases (M4)
    ├── iouring/                     ← NEW PACKAGE (M2, //go:build linux && uring)
    │   ├── doc.go                   ← new — package overview + build-tag
    │   ├── ring.go                  ← new — Ring lifecycle (New, Close), mmap of SQ/CQ rings + SQE array
    │   ├── statx.go                 ← new — SubmitStatxBatch (prepares SQEs, calls io_uring_enter)
    │   ├── reap.go                  ← new — ReapCompletions (walks CQ ring, yields CQEs)
    │   ├── probe.go                 ← new — Probe (cheap kernel-availability check)
    │   └── ring_test.go             ← new — ring lifecycle + statx-batch happy-path on a tmpdir
    └── cmd/dude/
        ├── walker_uring.go          ← new — //go:build linux && uring — newUringWalker constructor
        ├── walker_uring_disabled.go ← new — //go:build !linux || !uring — sentinel-error constructor
        ├── main.go                  ← updated — --io-uring flag, --walker=uring resolution, dispatch
        ├── main_test.go             ← extended — --io-uring + --walker=uring parse + validation tests
        └── e2e_test.go              ← extended — 3-walker conformance + matrix
```

No new top-level packages outside `internal/iouring/`, `internal/walk/{lxshared,uring}/`. The existing `internal/errs/`, `internal/walk/{coord,stdlib,linux,doc.go}`, and other Phase 0–4 packages remain in place; M1 moves *files* between `internal/walk/linux/` and `internal/walk/lxshared/` but does not change the linux package's public API.

---

## 4. File-by-file

This section gives the **intent and contract** for each Phase 5 file change. Full implementation derives from SPEC.md.

### 4.1 `internal/walk/lxshared/*` (M1 — extracted from `internal/walk/linux/`)

New package. Verbatim moves of the pure-function helpers from `internal/walk/linux/`, with three changes:

1. Package declaration: `package lxshared` (was `package linux`).
2. Exports: existing in-package-private names are exported:
   - `parseDirents` → `ParseDirents` (**with the API redesign documented in § 1's "ParseDirents API redesign" bullet**: new return signature `(records int, bytesConsumed int, err error)`; no more `io.EOF` sentinel on yield-false).
   - `dirent` (struct) → `Dirent`
   - `getdentsBufSize` → `GetdentsBufSize`
   - `direntPrefixSize` → `DirentPrefixSize`
   - `statxMask` → `StatxMask`
   - `requiredStatxFields` → `RequiredStatxFields`
   - `errStatxIncomplete` → `ErrStatxIncomplete`
   - **`validateStatxMask`** (currently in `internal/walk/linux/statx.go`) → `ValidateStatxMask`. Signature: `func ValidateStatxMask(sx *unix.Statx_t) error` — returns `ErrStatxIncomplete` if `sx.Mask & RequiredStatxFields != RequiredStatxFields`, nil otherwise. Both walkers call this after every successful statx (linux walker: synchronous statx; uring walker: per successful CQE).
   - `statAt` → `StatAt`
   - `statxFlagsNoFollow`, `statxFlagsFollow` → exported
   - `statInfo` → `StatInfo`
   - `statxMode` → `StatxMode`
   - `statxFileInfo` (struct + methods) → `StatxFileInfo`
   - `classifyKind`, `buildEntry`, `entryBytes`, `dirBytes`, `isPermDenied`, `isNotFound`, `isCycle`, `emitBrokenSymlinkErr`, `openDirEINTR`, `readDirents` (the EINTR retry helper) → exported (`ClassifyKind`, `BuildEntry`, etc.)
   - Test seam variables (`readDirentsFn`, `statAtFn`) move to `lxshared` and are exported as `ReadDirentsFn` and `StatAtFn`.
3. **`ParseDirents` API redesign**: the new signature replaces the old one in both walkers. Linux-walker callsites in `internal/walk/linux/walker.go` change from `_, perr := parseDirents(buf, n, yield)` to `_, _, perr := lxshared.ParseDirents(buf, n, yield)` and drop the `!errors.Is(perr, io.EOF)` guard (perr is now nil on yield-false; the malformed-dirent path triggers exactly when perr != nil, no sentinel comparison needed). Phase 4's `walker_edge_test.go` cancellation-via-seam tests update to no longer expect io.EOF from the parser. NEW tests in `lxshared/dirent_test.go`: (a) `TestParseDirents_BatchedConsumption` — fills a `buf` with 10 records, calls `ParseDirents` with a yield that stops at 4 records, asserts `(records=4, bytesConsumed=offset_after_record_4, err=nil)`; then calls again on `buf[bytesConsumed:n]` and asserts the remaining 6 records yield; (b) `TestParseDirents_YieldFalseHasNoEOF` — asserts `err == nil`, NOT `io.EOF`, when yield stops the parse; (c) `TestParseDirents_MalformedReturnsConsumedOffset` — injects a malformed record at position 5; asserts `bytesConsumed` points at the start of the malformed record (so the caller knows how far it got).

The `//go:build linux` constraint applies to every file (uring is a strict subset).

`AIDEV-NOTE:` on the extraction decision — three walkers sharing one copy of these helpers is the right cost tradeoff. Phase 4's "intentional duplication" rationale (PHASE_4.md § 4.5) covered the *first* duplication (stdlib's helpers, written for `os.FileInfo`, vs linux's, written for `statxFileInfo`). A *third* copy of `classifyKind`/`buildEntry`/`entryBytes`/`dirBytes`/`isPermDenied`/`isNotFound`/`isCycle`/`emitBrokenSymlinkErr` for the uring walker — when uring's per-CQE classification is structurally identical to linux's per-entry classification — crosses the line where duplication risk exceeds extraction risk. Stdlib's helpers stay separate because they consume `os.FileInfo`, not `*unix.Statx_t`.

The moved test files (`*_test.go`) come with their assertions intact; the `_test.go` files only need the package-name change (`package linux` → `package lxshared`) and the local-symbol references (`parseDirents` → `ParseDirents`) updated mechanically.

**Validation: linux byte-identity.** After the M1 commit, run the full Phase 3 13-combo × Phase 4 cross-walker matrix under `--walker=linux`: output must be byte-identical to the matrix's pre-M1 baseline. This is the regression gate — Phase 5 must not regress linux.

### 4.2 `internal/walk/linux/*` updates (M1 — minor edits)

The linux walker thins out:

- `getdents.go` shrinks to just the `readDirentsFn` test-seam binding. The parser, buffer size, and dirent struct move to `lxshared`. The `readDirentsFn` var stays in `linux/` because the linux walker tests inject malformed dirents through it; the var binds to `lxshared.ReadDirents`.
- `statx.go` shrinks to the `statAtFn` test-seam binding. The statx mask, statx wrapper, file-info adapter, statxMode helper, AND `validateStatxMask` all move to `lxshared`. The `statAtFn` var binds to `lxshared.StatAt`.
- `walker.go` keeps the Walker struct, `WalkRoot`, `workerLoop`, `processJob`, `processDirent`, `handleOpenErr`, `handleReaddirErr`, `classifyMetadataErr`, `pushSubdirs`, `sendBatch`. The intentional-duplication helpers (`classifyKind`, `buildEntry`, etc.) become `lxshared.ClassifyKind(...)`, `lxshared.BuildEntry(...)`, etc. Walker-receiver methods stay because they thread `w.perm`, `w.verbose`, etc. The `ParseDirents` callsite inside `processJob`'s streamLoop updates to the new 3-return signature: `_, _, perr := lxshared.ParseDirents(getdentsBuf, n, func(d lxshared.Dirent) bool { ... })` and the surrounding `errors.Is(perr, io.EOF)` clause is removed (yield-false now returns nil error, not io.EOF). The semantics are preserved: malformed dirent → `perr != nil` → handleReaddirErr default branch; cancellation-via-yield → `perr == nil` AND the walker checks its `cancelled` flag (already captured in the closure).

The `readDirBatchSize = 4096` constant stays in `walker.go` (it's SPEC-mandated and the walker is the one that consumes it).

**Linux-walker tests** (`walker_test.go`, `walker_edge_test.go`) keep their existing assertions but switch to `lxshared.ReadDirentsFn` / `lxshared.StatAtFn` for the seam-swap. Any test that asserted `errors.Is(perr, io.EOF)` from the parser is updated (Phase 4's `walker_edge_test.go` malformed-dirent test should still pass because it expects a non-EOF error from a malformed record; cancellation-via-yield tests no longer see io.EOF). The tests are run from the linux walker's perspective; the seams are now in `lxshared`.

### 4.3 `internal/iouring/doc.go` (M2)

```go
//go:build linux && uring

// Package iouring is a minimal Go wrapper around the Linux io_uring
// syscalls. It exposes only what the Phase 5 uring walker needs:
// per-worker Ring lifecycle (New, Close) and batched IORING_OP_STATX
// submission + completion reaping.
//
// AIDEV-NOTE: This package is intentionally narrow. It does NOT expose
// general SQE preparation, fixed files, polling mode, multi-shot ops,
// or any operation other than IORING_OP_STATX. Widening the surface is
// out of scope for Phase 5 — see PHASE_5.md § 7. If a future phase
// needs broader io_uring usage (e.g. IORING_OP_OPENAT batching, or
// IORING_OP_GETDENTS), the right move is a follow-up package design,
// not piecemeal expansion here.
//
// Built on golang.org/x/sys/unix's SYS_IO_URING_SETUP /
// SYS_IO_URING_ENTER syscall-number constants invoked via
// unix.Syscall6; no third-party dep. The io_uring ABI structs
// (IoUringParams, IoUringSqe, IoUringCqe, ...) and opcode/flag/offset
// constants are mirrored from <linux/io_uring.h> in this package
// because x/sys v0.45.0 does not export them.
package iouring
```

### 4.4 `internal/iouring/ring.go` (M2)

The Ring is a per-worker io_uring instance. Lifecycle: `New(depth uint32) (*Ring, error)` allocates and mmaps the SQ/CQ rings + SQE array; `Close()` munmaps and closes the fd.

**ABI definitions live in `ring.go` (or a sibling `abi.go`) because `golang.org/x/sys v0.45.0` exports only the syscall numbers** (`SYS_IO_URING_SETUP`, `SYS_IO_URING_ENTER`, `SYS_IO_URING_REGISTER`). The struct types (`io_uring_params`, `io_uring_sqe`, `io_uring_cqe`, `io_sqring_offsets`, `io_cqring_offsets`) and the `IORING_OP_*` / `IORING_ENTER_*` / `IORING_OFF_*` constants are mirrored from `<linux/io_uring.h>` (kernel 5.6 baseline). Struct field layouts MUST match the kernel ABI exactly — `Go struct alignment` and `padding` get this right for the canonical types as long as we use `uint32` / `uint64` / `int32` and explicit padding fields where the C struct has anonymous unions. Layout snippet:

```go
// IoUringParams mirrors struct io_uring_params from <linux/io_uring.h>.
// Stable since kernel 5.4 (additive-only thereafter).
type IoUringParams struct {
    SqEntries    uint32
    CqEntries    uint32
    Flags        uint32
    SqThreadCPU  uint32
    SqThreadIdle uint32
    Features     uint32
    WqFd         uint32
    Resv         [3]uint32
    SqOff        IoSqringOffsets
    CqOff        IoCqringOffsets
}

// (Similar mirrored structs: IoSqringOffsets, IoCqringOffsets, IoUringSqe, IoUringCqe.
//  Constants: IORING_OP_STATX = 21, IORING_ENTER_GETEVENTS = 1 << 0,
//  IORING_OFF_SQ_RING = 0, IORING_OFF_CQ_RING = 0x8000000, IORING_OFF_SQES = 0x10000000.)
```

```go
//go:build linux && uring

package iouring

import (
    "fmt"
    "syscall"
    "unsafe"

    "golang.org/x/sys/unix"  // for SYS_IO_URING_SETUP, SYS_IO_URING_ENTER, mmap helpers
)

// statxBatchSize is the maximum number of IORING_OP_STATX SQEs the
// walker submits in one io_uring_enter round-trip. Sizing rationale:
//
//   - Linux io_uring ring queue depth must be a power of two; 256 is
//     the smallest power of two that meaningfully amortizes the
//     io_uring_enter syscall cost.
//   - Most directories have fanout < 256 (typical filesystem layouts
//     skew small); a batch == one directory's worth of entries is the
//     common case.
//   - Larger batches (1024+) overflow per-worker memory budgets
//     without proportional speedup — the kernel saturates at ~256
//     in-flight statx ops per ring on typical hardware.
//
// AIDEV-NOTE: This is also the ring queue depth (SQ size == CQ size ==
// 256). If a directory has > 256 entries we issue multiple batches
// per directory; the walker's per-job loop handles this naturally.
const statxBatchSize = 256

// Ring is a per-worker io_uring instance. The zero value is not
// ready; use New().
//
// AIDEV-NOTE: NOT safe for concurrent use. Each worker owns one Ring
// for the worker's lifetime. Sharing across workers would require
// mutexing every SubmitStatxBatch / ReapCompletions call, defeating
// the batching win.
type Ring struct {
    fd     int
    sqRing []byte // mmaped (SQ ring head/tail/array)
    cqRing []byte // mmaped (CQ ring head/tail/CQE array)
    sqes   []byte // mmaped (SQE array, distinct from sqRing because the kernel can pin it separately)
    params IoUringParams
    // Cached offsets / masks derived from params (head, tail, mask, array)
    // are computed once in New() and cached on the Ring; see ring.go for the
    // exact field layout.
}

// New creates a Ring with the given queue depth (must be a power of
// two; statxBatchSize is the canonical value). Returns (nil,
// ENOSYS) on a kernel without io_uring; (nil, EPERM) under seccomp
// or capability restrictions.
//
// AIDEV-NOTE: The Ring takes ownership of the io_uring fd. The fd is
// closed by Close(); the SQ/CQ ring mmaps and the SQE mmap are
// munmapped by Close(). Lifecycle is per-worker; a Ring leaked through
// a missing Close() will leak a kernel-side ring buffer too.
func New(depth uint32) (*Ring, error) {
    if depth == 0 || depth&(depth-1) != 0 {
        return nil, fmt.Errorf("io_uring ring depth must be a non-zero power of two, got %d", depth)
    }
    var params IoUringParams
    // unix.Syscall6 because golang.org/x/sys/unix does NOT export an
    // IoUringSetup wrapper at v0.45.0 — only the syscall number.
    r1, _, e1 := unix.Syscall6(unix.SYS_IO_URING_SETUP, uintptr(depth), uintptr(unsafe.Pointer(&params)), 0, 0, 0, 0)
    if e1 != 0 {
        return nil, fmt.Errorf("io_uring_setup(%d): %w", depth, syscall.Errno(e1))
    }
    fd := int(r1)
    // mmap the SQ ring, CQ ring, and SQE array per the io_uring(7) ABI.
    // ... (see implementation; ~50 lines)
}

// Close unmaps the rings and closes the io_uring fd. Idempotent;
// calling Close on an already-closed Ring is a no-op.
func (r *Ring) Close() error { /* ... */ }
```

`AIDEV-NOTE:` mmap dance — `io_uring(7)` requires three separate mmaps: the SQ ring (head/tail/mask/array of u32 indices), the CQ ring (head/tail/mask/array of `io_uring_cqe`), and the SQE array. The kernel exposes the relevant offsets via `params.SqOff` / `params.CqOff`. Map them with `PROT_READ | PROT_WRITE`, `MAP_SHARED | MAP_POPULATE`, and `offset = IORING_OFF_SQ_RING / IORING_OFF_CQ_RING / IORING_OFF_SQES`. The byte slices are unsafe-cast into the kernel's struct layout via `unsafe.Pointer(&buf[0])`. The ABI is stable since kernel 5.4.

`AIDEV-NOTE:` on rolling our own — SPEC § 14 lists `github.com/iceber/iouring-go` as TBD. We choose to write ~400 LOC of focused io_uring code rather than vendor a stretch-goal dep. The cost: more code in-tree, more bugs to find. The benefit: no dep churn, no migration risk, surface matches our actual needs. If `internal/iouring` exceeds 600 LOC, M2's PR description should call this out and the operator may pivot to a third-party dep — this is a documented escape hatch, not a sunk-cost trap.

### 4.5 `internal/iouring/statx.go` (M2)

Batched statx submission.

```go
//go:build linux && uring

package iouring

import (
    "unsafe"

    "golang.org/x/sys/unix"
)

// StatxRequest is one entry in a batch. The kernel reads Path at
// execute time, so Path's underlying bytes MUST remain pinned (not
// GC'd, not overwritten) until ReapCompletions has yielded the
// matching CQE.
//
// AIDEV-NOTE: Path is a null-terminated C string pointer. Go's GC
// can't move []byte's underlying storage, but it CAN reclaim it if
// no live reference exists. The walker pins the path buffers in a
// per-worker fixed-size array ([statxBatchSize][NAME_MAX+1]byte) that
// lives for the entire WalkRoot — no per-batch reallocation, no GC
// races.
type StatxRequest struct {
    Dirfd    int32
    Path     *byte           // null-terminated; kernel reads it at execute time
    Flags    int32           // unix.AT_STATX_SYNC_AS_STAT | AT_SYMLINK_NOFOLLOW (or just AT_STATX_SYNC_AS_STAT for -L follow)
    Mask     uint32          // lxshared.StatxMask
    Out      *unix.Statx_t   // kernel writes here; caller-owned, kept alive until ReapCompletions
    UserData uint64          // echoed in the CQE for caller-side matching (typically the batch-local index)
}

// SubmitStatxBatch prepares `len(reqs)` SQEs in the submission ring,
// then calls io_uring_enter to submit them all and wait for at least
// `len(reqs)` completions. Returns the number of completions waiting
// to be reaped (typically == len(reqs)).
//
// **Blocking semantics:** SubmitStatxBatch does NOT return until all
// submitted SQEs have completed (or the kernel returns an error from
// io_uring_enter). The single io_uring_enter syscall passes
// toSubmit=len(reqs), minComplete=len(reqs), flags=IORING_ENTER_GETEVENTS;
// the kernel only returns to userspace when at least minComplete CQEs
// are available. This guarantees the kernel holds no async pointers
// into our pathBufs / statxOut memory after SubmitStatxBatch returns,
// which is what makes the buffer lifetime contract (§ 1 "Buffer
// lifetime and pinning") safe without runtime.Pinner. See also the
// cancellation contract in § 1 — cancellation is checked BETWEEN
// batches, not mid-batch, because of this blocking semantics.
//
// MUST NOT be called concurrently on the same Ring.
//
// AIDEV-NOTE: This combines submit + wait into one io_uring_enter call.
// The reduction from "submit + reap with separate syscalls" to "one
// round-trip" is a meaningful chunk of the uring win — keep the API
// at this granularity.
func (r *Ring) SubmitStatxBatch(reqs []StatxRequest) (int, error) {
    if len(reqs) == 0 {
        return 0, nil
    }
    if uint32(len(reqs)) > r.params.SqEntries {
        return 0, fmt.Errorf("statx batch of %d exceeds ring depth %d", len(reqs), r.params.SqEntries)
    }
    // Per-SQE preparation: mirror io_uring_prep_statx from liburing.
    // The SQE struct is mirrored locally as IoUringSqe (see ring.go's
    // ABI section); we write directly into the mmapped SQE array
    // keyed off r.sqes.
    // ... (see implementation; ~80 lines incl. SQ-tail write barrier)

    // unix.Syscall6 with IORING_ENTER_GETEVENTS = 1<<0, no sigmask.
    // golang.org/x/sys/unix v0.45.0 does NOT export IoUringEnter —
    // we go through the raw syscall.
    r1, _, e1 := unix.Syscall6(
        unix.SYS_IO_URING_ENTER,
        uintptr(r.fd),
        uintptr(len(reqs)),                       // to_submit
        uintptr(len(reqs)),                       // min_complete
        uintptr(IoringEnterGetevents),            // flags
        0, 0,                                     // sig, sigsz (unused)
    )
    if e1 != 0 {
        return 0, fmt.Errorf("io_uring_enter: %w", syscall.Errno(e1))
    }
    return int(r1), nil
}
```

`AIDEV-NOTE:` SQ tail/head update ordering — the io_uring ABI requires the userspace to update the SQ array (mapping userspace SQE index → kernel SQE slot), then bump the SQ tail with a release-store. We use `atomic.StoreUint32` on the SQ tail pointer to enforce the release semantics. The CQ side: we read the CQ head with `atomic.LoadUint32`, walk CQEs in the array, then update CQ head with `atomic.StoreUint32`. The kernel reads/writes its side with the matching barriers. Getting this wrong is the most likely class of bug for this package; see M2's test plan.

### 4.6 `internal/iouring/reap.go` (M2)

```go
//go:build linux && uring

package iouring

import (
    "sync/atomic"
)

// CQE is one io_uring completion entry, decoded from the CQ array.
type CQE struct {
    UserData uint64
    Res      int32 // negative errno on failure; 0 on success
    Flags    uint32
}

// ReapCompletions walks the CQ ring, yielding each completed CQE to
// the callback. Stops when the ring is drained. Returns the number of
// CQEs yielded.
//
// MUST NOT be called concurrently on the same Ring.
//
// AIDEV-NOTE: The walker calls ReapCompletions immediately after
// SubmitStatxBatch (in the same workerLoop iteration). The CQE order
// is NOT the SQE submission order — the kernel may complete statx
// requests in any order. The walker matches CQEs to dirents via the
// UserData field (the batch-local index of the dirent that produced
// the SQE).
func (r *Ring) ReapCompletions(yield func(CQE) bool) int {
    /* ... atomic CQ head/tail walk; see implementation; ~40 lines ... */
}
```

### 4.7 `internal/iouring/probe.go` (M2)

```go
//go:build linux && uring

package iouring

// Probe reports whether io_uring AND the IORING_OP_STATX opcode are
// available on the current kernel. Cheap (one io_uring_setup with
// depth=2 + one real statx SQE round-trip; immediate close on
// completion). Returns false on:
//   - io_uring unavailable: ENOSYS (pre-5.1 kernel) or EPERM (seccomp / capability filter).
//   - IORING_OP_STATX unsupported: probe SQE's CQE.Res is -EINVAL or -EOPNOTSUPP.
//   - Any other unexpected condition (treat as unavailable rather than
//     partially-available — falling back to the linux walker is safer
//     than running with a kernel that misbehaves on our hot path).
//
// AIDEV-NOTE: Verifying the OPCODE (not just the base interface) is
// load-bearing for correctness. A kernel with io_uring_setup but
// without IORING_OP_STATX would return -EINVAL on every CQE, which
// the walker's classifyMetadataErr would route to per-entry Other++
// counters — silently producing zero-byte accounting under what looks
// like a successful walk. The opcode-availability probe is the gate
// that prevents this; see PHASE_5.md § 1's "Runtime kernel probe with
// silent fallback" bullet for the contract.
//
// Phase 5 walkers call Probe at WalkRoot start. A failed probe
// triggers silent fallback to linux.Walker (per SPEC § 13 Phase 5
// "runtime detection with silent fallback"). One verbose log per
// WalkRoot — not per worker — so the operator sees the fallback
// exactly once.
func Probe() bool {
    r, err := New(2)
    if err != nil {
        return false
    }
    defer r.Close()
    // Submit one real IORING_OP_STATX against a known path.
    var out unix.Statx_t
    rootBytes := [...]byte{'/', 0}
    req := StatxRequest{
        Dirfd:    unix.AT_FDCWD,
        Path:     &rootBytes[0],
        Flags:    unix.AT_STATX_SYNC_AS_STAT,
        Mask:     0, // we don't need the data; we need the opcode to be honored
        Out:      &out,
        UserData: 0,
    }
    if _, err := r.SubmitStatxBatch([]StatxRequest{req}); err != nil {
        return false
    }
    var ok bool
    r.ReapCompletions(func(cqe CQE) bool {
        ok = cqe.Res == 0
        return false // stop after the first CQE
    })
    return ok
}
```

### 4.8 `internal/iouring/ring_test.go` (M2)

Test plan for the iouring primitives. Five tests, all `//go:build linux && uring`:

1. `TestRingLifecycle` — `New(256)` succeeds, `Close()` clean; goleak-clean on the test.
2. `TestRingInvalidDepth` — `New(0)`, `New(7)`, `New(3)` all return errors (non-power-of-two / zero).
3. `TestProbeAvailable` — `Probe()` returns true under normal CI; on pre-5.6 kernels, the test SKIPS via `t.Skip()` if `Probe()` is false (CI runners are well past this).
4. `TestProbeRejectsIoUringSetupFailure` — inject a `Setup` failure (test seam: `setupFn` package-private var); `Probe()` returns false; no leaked fd / mmap.
5. `TestProbeRejectsStatxOpUnsupported` — submit/probe path mocked to return `-EINVAL` from the probe SQE's CQE; `Probe()` returns false. Catches a regression of codex finding #2 (kernel with io_uring but without IORING_OP_STATX must NOT pass the probe).
6. `TestStatxBatchHappyPath` — Create a tmpdir with 10 files; open dirfd; submit a batch of 10 statx SQEs (one per file); reap completions; assert all 10 have `Res == 0` and `Out` fields are populated; assert `SubmitStatxBatch` blocked until all CQEs were ready (no half-completed state visible).
7. `TestStatxBatchOnEPERM` — Tries to statx a file inside an unreadable directory; the CQE's `Res` is `-EACCES`. (Skipped under root.)
8. `TestStatxBatchSubmitIsBlocking` — Submit a batch; assert `time.Since(start)` is bounded by the kernel's statx latency, NOT zero (i.e. the call did wait for completions). Belt-and-suspenders for the blocking-submit invariant.

Concurrent-use behavior is NOT tested at the iouring layer — the walker's per-worker Ring ownership is the contract.

### 4.9 `internal/walk/uring/doc.go` (M3)

```go
//go:build linux && uring

// Package uring implements the Phase 5 uring walker: an alternative
// linux walker that uses io_uring to submit per-directory batches of
// IORING_OP_STATX SQEs instead of one synchronous unix.Statx per
// dirent.
//
// The walker satisfies the same walk.Walker interface as the stdlib
// and linux walkers, produces byte-identical stable-subset JSON for
// the same input (SPEC § 11.3, PHASE_5.md § 6 DoD), and falls back
// silently to the linux walker if the kernel lacks io_uring support
// at runtime (PHASE_5.md § 4.10).
//
// AIDEV-NOTE: Phase 5 is a stretch milestone with a decision gate at
// M6 (see PHASE_5.md). If the SPEC § 12 tracked-goal threshold is
// not met on the reference dataset, this package stays in-tree but
// the CHANGELOG documents that --io-uring is "available but not
// recommended."
package uring
```

### 4.10 `internal/walk/uring/walker.go` (M3)

Sibling Walker implementation. Structure mirrors `internal/walk/linux/walker.go`.

```go
//go:build linux && uring

package uring

import (
    "context"
    "errors"
    "fmt"
    "io"
    "path/filepath"
    "runtime"
    "sync"

    "golang.org/x/sys/unix"

    "github.com/jafo/dude/internal/iouring"
    "github.com/jafo/dude/internal/model"
    "github.com/jafo/dude/internal/walk"
    "github.com/jafo/dude/internal/walk/coord"
    "github.com/jafo/dude/internal/walk/lxshared"
)

// Walker is the Phase 5 io_uring walker. Per-WalkRoot it probes
// io_uring availability; on failure, silently delegates to the
// fallback walker (typically internal/walk/linux.Walker).
//
// AIDEV-NOTE: The control flow is byte-for-byte the same as
// linux.Walker. Per-entry mechanics (batched IORING_OP_STATX vs
// synchronous unix.Statx) are the only divergence. The conformance
// matrix in cmd/dude/e2e_test.go is the regression gate.
type Walker struct {
    fallback walk.Walker

    perm      func(path string)
    verbose   func(path string, err error)
    brokenSym func(path string)
    cycleLog  func(path string)
}

// NewWalker constructs a uring walker that falls back to `fallback`
// when the runtime kernel probe fails. The CLI wires fallback =
// linux.NewWalker() (PHASE_5.md § 4.13).
func NewWalker(fallback walk.Walker) *Walker {
    return &Walker{fallback: fallback}
}

func (w *Walker) SetPermReporter(perm func(path string)) {
    w.perm = perm
    if w.fallback != nil {
        w.fallback.SetPermReporter(perm)
    }
}
// (similar for SetVerboseLogger, SetBrokenSymlinkReporter,
// SetCycleReporter — they forward to fallback so the fallback's
// callbacks match)

// WalkRoot drains one root operand. SPEC § 6.2 / § 6.3.
func (w *Walker) WalkRoot(ctx context.Context, opts model.WalkOptions, root model.RootSpec, sink chan<- model.ReducerInput) error {
    // Probe kernel io_uring support. If unavailable, fall back.
    if !iouring.Probe() {
        if w.verbose != nil {
            w.verbose(root.Path, errors.New("io_uring unavailable; falling back to linux walker"))
        }
        return w.fallback.WalkRoot(ctx, opts, root, sink)
    }

    // Probe statx separately — io_uring is one capability, IORING_OP_STATX
    // is another. The probe path uses lxshared.StatAt against /.
    var probe unix.Statx_t
    if err := lxshared.StatAt(unix.AT_FDCWD, "/", false, &probe); errors.Is(err, unix.ENOSYS) {
        return fmt.Errorf("statx(2) not supported by this kernel; use --walker=stdlib: %w", err)
    }

    walkCtx, walkCancel := context.WithCancel(ctx)
    defer walkCancel()

    workers := opts.Workers
    if workers <= 0 {
        workers = runtime.NumCPU()
    }

    c := coord.New(walkCtx, workers)
    c.AddInFlight(1)
    c.Push(model.DirJob{
        Path:    root.Path,
        Dev:     root.Dev,
        Ino:     root.Ino,
        Blocks:  root.Blocks,
        Size:    root.Size,
        Depth:   0,
        RootIdx: root.Idx,
    })

    var wg sync.WaitGroup
    for i := 0; i < workers; i++ {
        wg.Add(1)
        go func() {
            defer wg.Done()
            w.workerLoop(walkCtx, opts, c, sink, root.Dev)
        }()
    }
    wg.Wait()

    if err := c.RootError(); err != nil {
        return err
    }
    if err := walkCtx.Err(); err != nil {
        return err
    }
    return nil
}

// workerLoop allocates its per-worker reusable buffers ONCE on
// goroutine entry. In addition to Phase 4's getdentsBuf and statxBuf,
// the uring walker carries:
//   - ring:     a per-worker iouring.Ring (depth = statxBatchSize)
//   - pathBufs: per-worker arena of [statxBatchSize][NAME_MAX+1]byte
//               null-terminated path bytes the kernel reads at execute time
//   - statxOut: per-worker arena of [statxBatchSize]unix.Statx_t the kernel writes
//   - reqBuf:   per-worker slice of [statxBatchSize]iouring.StatxRequest, the batch
//   - dbuf:     per-worker slice of [statxBatchSize]lxshared.Dirent, the dirent records
//               we collected from one ParseDirents pass
//
// All four MUST be heap-allocated (constructed via make([]T, N)),
// NOT declared as local-variable arrays — see PHASE_5.md § 1 "Buffer
// lifetime and pinning." Goroutine stacks can be relocated on growth;
// the kernel asynchronously reads/writes into these buffers during
// SubmitStatxBatch and a stack relocation mid-syscall would invalidate
// the pointers. Heap addresses are stable under Go's non-moving GC.
// We do NOT use runtime.Pinner because SubmitStatxBatch is blocking
// (returns only after all CQEs are ready), so the kernel has no
// async pointer-holders after the syscall returns.
//
// Total per-worker working set: ~130 KiB on top of Phase 4's 64 KiB
// getdents buffer. Ring depth (256) matches statxBatchSize.
//
// AIDEV-NOTE: If iouring.New fails after the WalkRoot-level Probe
// succeeded (e.g. ENOMEM from the mmap), the worker propagates the
// error via c.SetRootError and exits. This is treated as a fatal
// WalkRoot error — we do NOT mid-walk fall back to the linux walker
// because that would interleave two walkers' batches into one root's
// output. Fall back happens only at the WalkRoot entry probe.
func (w *Walker) workerLoop(walkCtx context.Context, opts model.WalkOptions, c *coord.Coordinator, sink chan<- model.ReducerInput, rootDev uint64) {
    ring, err := iouring.New(uint32(iouring.StatxBatchSize))
    if err != nil {
        c.SetRootError(fmt.Errorf("io_uring_setup: %w", err))
        return
    }
    defer ring.Close()

    var (
        getdentsBuf [lxshared.GetdentsBufSize]byte
        statxBuf    unix.Statx_t
    )
    // Heap-allocated per-worker arenas; kernel reads/writes into these
    // asynchronously, so they must NOT live on the relocatable stack.
    pathBufs := make([][unix.NAME_MAX + 1]byte, iouring.StatxBatchSize)
    statxOut := make([]unix.Statx_t, iouring.StatxBatchSize)
    reqBuf   := make([]iouring.StatxRequest, iouring.StatxBatchSize)
    dbuf     := make([]lxshared.Dirent, iouring.StatxBatchSize)

    for {
        job, ok := c.Pop()
        if !ok {
            return
        }
        w.processJob(walkCtx, opts, c, sink, job, rootDev, ring, getdentsBuf[:], &statxBuf, pathBufs, statxOut, reqBuf, dbuf)
        c.Done()
    }
}

// processJob is structurally identical to linux.Walker.processJob,
// with one substitution: the inner "iterate dirents, call statx per
// dirent" loop is replaced by "collect up to statxBatchSize dirents,
// submit one batch, reap, classify CQEs in batch-local order."
//
// AIDEV-NOTE: The per-entry classification logic (kind, -x check,
// -L target follow, -L cycle check, accumulate into working / pending,
// 4096-cap flush) runs PER CQE, not in a separate post-statx pass.
// This preserves the linux walker's per-entry semantics — the only
// thing that's batched is the kernel-side statx work.
//
// AIDEV-NOTE: Cancellation is checked BETWEEN batches (at the top of
// the outer streamLoop and again after each ReapCompletions returns),
// NOT mid-batch. SubmitStatxBatch is blocking; abandoning a batch
// in flight would race the kernel's writes into pathBufs / statxOut
// against ring teardown. See PHASE_5.md § 1 "Cancellation under uring
// walker" for the contract.
func (w *Walker) processJob(/* ... */) {
    /* ... open dirfd ... */

streamLoop:
    for {
        if walkCtx.Err() != nil {
            return // cancellation between getdents calls
        }
        n, gerr := lxshared.ReadDirentsFn(walkCtx, dirfd, getdentsBuf)
        if n > 0 {
            // Consume one getdents chunk in successive batches of up
            // to statxBatchSize dirents. ParseDirents (M1 redesigned
            // API) returns bytesConsumed so we can resume from the
            // right offset on the next batch round.
            consumed := 0
            for consumed < n {
                filled := 0
                batchFull := false
                _, bc, perr := lxshared.ParseDirents(getdentsBuf[consumed:n], n-consumed, func(d lxshared.Dirent) bool {
                    if walkCtx.Err() != nil {
                        return false // caller-side cancellation
                    }
                    if filled >= iouring.StatxBatchSize {
                        batchFull = true
                        return false // caller-side batch-full
                    }
                    // Pin the dirent's name into our per-batch path arena.
                    nb := copy(pathBufs[filled][:unix.NAME_MAX], d.Name)
                    pathBufs[filled][nb] = 0 // null terminator
                    reqBuf[filled] = iouring.StatxRequest{
                        Dirfd:    int32(dirfd),
                        Path:     &pathBufs[filled][0],
                        Flags:    lxshared.StatxFlagsNoFollow,
                        Mask:     lxshared.StatxMask,
                        Out:      &statxOut[filled],
                        UserData: uint64(filled),
                    }
                    dbuf[filled] = d
                    filled++
                    return true
                })
                if perr != nil {
                    // Malformed dirent — surface via handleReaddirErr's
                    // default branch (Other++) and abandon further
                    // enumeration of this dir.
                    readErr = perr
                    break streamLoop
                }
                if filled == 0 {
                    // Nothing to submit (only cancellation flagged before any
                    // dirent was collected, or the chunk was all .,..);
                    // advance offset and continue.
                    consumed += bc
                    if walkCtx.Err() != nil {
                        return
                    }
                    continue
                }
                // Submit and wait. Blocking — returns when ALL filled
                // CQEs are ready.
                if _, serr := ring.SubmitStatxBatch(reqBuf[:filled]); serr != nil {
                    readErr = serr
                    break streamLoop
                }
                // Reap all CQEs in this batch in completion order. The
                // CQE order is NOT submission order; UserData carries
                // the batch-local index that routes back to dbuf /
                // statxOut. Cancellation is NOT checked inside the
                // callback — see processJob's AIDEV-NOTE on
                // "Cancellation is checked BETWEEN batches."
                _ = ring.ReapCompletions(func(cqe iouring.CQE) bool {
                    idx := int(cqe.UserData)
                    childPath := filepath.Join(job.Path, string(dbuf[idx].Name))
                    if cqe.Res < 0 {
                        w.classifyMetadataErr(childPath, syscall.Errno(-cqe.Res), &runningErrs)
                        return true // keep reaping the rest of the batch
                    }
                    // Per-CQE statx mask validation — the kernel may
                    // succeed (Res == 0) while clearing requested
                    // mask bits on unusual filesystems. The linux
                    // walker checks this synchronously via
                    // validateStatxMask; we do the same per CQE.
                    if err := lxshared.ValidateStatxMask(&statxOut[idx]); err != nil {
                        w.classifyMetadataErr(childPath, err, &runningErrs)
                        return true
                    }
                    w.classifyAndAccumulate(walkCtx, opts, sink, job, rootDev, dirfd, &statxOut[idx], dbuf[idx], &working, &pending, &runningErrs)
                    return true
                })
                consumed += bc
                if walkCtx.Err() != nil {
                    return // cancellation between batches
                }
                // Loop continues if batchFull AND consumed < n;
                // otherwise the inner for falls through.
                _ = batchFull // documented; not used directly because consumed < n is the loop condition
            }
        }
        if gerr != nil {
            if errors.Is(gerr, io.EOF) {
                break streamLoop
            }
            readErr = gerr
            break streamLoop
        }
    }

    /* final batch send + push subdirs — identical to linux walker */
}

// classifyAndAccumulate runs the linux walker's processDirent pipeline
// AFTER the statx is already done. The statx data lives in statxOut;
// the per-CQE branch in processJob fed it in.
func (w *Walker) classifyAndAccumulate(/* ... */) bool {
    /* fi := lxshared.StatxFileInfo{Sx: sxOut, Name: name};
     * kind := lxshared.ClassifyKind(fi);
     * (-x check; --exclude check; -L target follow via lxshared.StatAt
     * with follow=true; kind reclassify; -L -x re-check; -L cycle check;
     * push subdir OR build leaf entry; 4096-cap flush — all identical
     * to linux.Walker.processDirent) */
}

// handleOpenErr, handleReaddirErr, classifyMetadataErr, pushSubdirs,
// sendBatch — verbatim port from linux walker (PHASE_4.md § 4.5's
// "intentional duplication" argument now applies between uring and
// linux walkers; the conformance tests are the regression gate).
```

`AIDEV-NOTE:` on why `-L` follow is synchronous, not batched — symlink fraction in real trees is typically 1–5% of all entries. Batching the follow path would double the SQE-preparation code surface (two flag sets, two output arrays, more CQE matching state) for marginal speedup. The synchronous follow path uses `lxshared.StatAt` and matches the linux walker exactly.

`AIDEV-NOTE:` on cancellation mid-batch — the `ReapCompletions` callback checks `walkCtx.Err()` per CQE. When cancellation fires mid-batch, the walker stops yielding CQEs (returns `false` from the callback). The remaining CQEs are NOT reaped — they stay in the CQ ring until the next `ReapCompletions` call or until the ring is `Close`d. The deferred `ring.Close()` in `workerLoop` cleans up regardless. The kernel will have already executed the statx work (no way to cancel in-flight syscalls), but userspace doesn't waste cycles on it.

### 4.11 `internal/walk/uring/walker_test.go` (M3)

Unit-level + small-tree happy-path tests. Mirror `internal/walk/linux/walker_test.go`'s tests:

1. `TestWalker_SingleFile` — one regular file; one DirBatch; correct sizes.
2. `TestWalker_NestedDirs` — root with one subdir holding one file; two DirBatches; second has SubdirCount=0.
3. `TestWalker_FanoutBatching` — root with 1000 files; ensure multiple statx batches per `processJob` invocation (at least `ceil(1000/256) = 4` `SubmitStatxBatch` calls per dir), and the final DirBatch has all 1000 entries (batched flush at 4096 if the fanout exceeds).
4. `TestWalker_EmptyDir` — emits one DirBatch with Entries=[], SubdirCount=0.
5. `TestWalker_Cancellation` — SIGINT → ctx done → workers exit clean; goleak-clean. Asserts the walker cancels BETWEEN batches, not mid-batch (the in-flight batch always completes; the next batch is skipped).
6. `TestWalker_PermDenied` — chmod-0 dir → PermDenied++ + sentinel callback fires.
7. `TestWalker_RootEnoent` — root path doesn't exist → c.SetRootError; WalkRoot returns the wrapped error.
8. `TestWalker_FallbackOnUringSetupFail` — inject a Probe-fail at the io_uring_setup layer (test seam: package-private `probeFn` variable defaulting to `iouring.Probe`; test swaps with a returns-false stub). Verifies the fallback walker's WalkRoot is called and the verbose logger emits "io_uring unavailable" exactly once.
9. `TestWalker_FallbackOnStatxOpUnsupported` — inject a Probe-fail at the IORING_OP_STATX layer (test seam: a `statxOpProbeFn` in `internal/iouring` or, equivalently, a higher-level `probeFn` that simulates -EINVAL on the probe SQE's CQE). Verifies the fallback walker's WalkRoot is called and the verbose logger emits "io_uring unavailable" exactly once. This is the test that catches the codex finding #2 regression: a kernel with io_uring but without IORING_OP_STATX must NOT proceed to per-entry walking.
10. `TestWalker_PerCqeStatxMaskValidation` — inject a successful CQE whose `statxOut[idx].Mask` clears `STATX_BLOCKS`. The walker MUST route the entry through `classifyMetadataErr` (default branch → `runningErrs.Other++`) and NOT include the entry in the DirBatch. Test seam: a CQE-mutator hook in the `internal/walk/uring/walker.go` (similar shape to Phase 4's `readDirentsFn` / `statAtFn` seams). This is the test that catches codex finding #3 regression.
11. `TestWalker_PerCqeNegativeRes` — inject a CQE with `Res = -EACCES`. The walker routes through `classifyMetadataErr` → `PermDenied++`. Verifies the per-CQE error taxonomy matches the linux walker's per-statx error taxonomy.
12. `TestWalker_BufferLifetimeOnHeap` — uses `runtime.SetFinalizer` to detect whether `pathBufs[i]` and `statxOut[i]` are reachable from the heap (NOT stack-allocated). If escape analysis ever changes to put them on the stack, this test catches it. Documented as a "guard test" for the codex finding #1 invariant.
13. `TestWalker_MalformedDirentMidStream` — inject a malformed dirent record halfway through a getdents buffer that has 300 records (so the batch boundary at 256 is crossed before the malformed record is hit). The walker MUST: complete the first 256-entry batch successfully (all CQEs reaped + classified), then on the second batch hit the malformed record at offset > 256, route through `handleReaddirErr`, abandon further enumeration of this dir, emit one final DirBatch with the in-progress accumulated `working` entries. Verifies the ParseDirents batch-resumption from M1 plus the malformed-dirent path remain compatible.

All `//go:build linux && uring`.

### 4.12 `cmd/dude/walker_uring.go` (M4)

```go
//go:build linux && uring

package main

import (
    "github.com/jafo/dude/internal/walk"
    "github.com/jafo/dude/internal/walk/linux"
    "github.com/jafo/dude/internal/walk/uring"
)

// uringWalkerAvailable reports whether this binary was built with the
// uring backend. With both the linux GOOS AND the `uring` build tag,
// returns true.
func uringWalkerAvailable() bool { return true }

// newUringWalker constructs the Phase 5 uring walker with the linux
// walker as its fallback target (used on kernels without io_uring).
func newUringWalker() walk.Walker {
    return uring.NewWalker(linux.NewWalker())
}
```

### 4.13 `cmd/dude/walker_uring_disabled.go` (M4)

```go
//go:build !linux || !uring

package main

import (
    "github.com/jafo/dude/internal/walk"
)

func uringWalkerAvailable() bool { return false }

// newUringWalker on non-uring builds returns nil. The CLI's
// validation in resolveWalker (§ 4.14) rejects --io-uring /
// --walker=uring at flag-parse time on non-uring builds, so this
// function is never called on the happy path. It exists so main.go's
// dispatch compiles on every (GOOS, build-tag) combination.
func newUringWalker() walk.Walker { return nil }
```

### 4.14 `cmd/dude/main.go` (M4 — `--io-uring` flag + dispatch + resolve)

Three changes:

1. **Add the flag**:
   ```go
   rootCmd.Flags().BoolVar(&rootOpts.ioUring, "io-uring", false, "Use io_uring batched statx backend (Linux only; requires -tags=uring build)")
   ```
2. **Extend `--walker` valid set** to include `uring`:
   ```go
   rootCmd.Flags().StringVar(&rootOpts.walker, "walker", "auto", "Walker implementation: auto|linux|stdlib|uring")
   ```
3. **Update `resolveWalker`** to handle the new combinations:
   ```go
   func resolveWalker(name string, ioUring bool) (string, error) {
       // Normalize --io-uring + --walker= combinations.
       if ioUring {
           switch name {
           case "auto", "linux", "uring":
               name = "uring"  // unify to the canonical walker name
           case "stdlib":
               return "", fmt.Errorf("--io-uring requires the linux/uring walker, not --walker=stdlib")
           default:
               // fall through to the default invalid-walker branch
           }
       }
       switch name {
       case "auto":
           if runtime.GOOS == "linux" {
               return "linux", nil  // auto does NOT pick uring; user must opt in
           }
           return "stdlib", nil
       case "linux":
           if runtime.GOOS != "linux" {
               return "", fmt.Errorf("--walker=linux is only available on linux (this binary was built for %s)", runtime.GOOS)
           }
           return "linux", nil
       case "uring":
           if runtime.GOOS != "linux" {
               return "", fmt.Errorf("--walker=uring is only available on linux (this binary was built for %s)", runtime.GOOS)
           }
           if !uringWalkerAvailable() {
               return "", fmt.Errorf("--walker=uring (and --io-uring) require the uring backend; rebuild with -tags=uring")
           }
           return "uring", nil
       case "stdlib":
           return "stdlib", nil
       default:
           return "", fmt.Errorf("invalid --walker=%q (want: auto|linux|stdlib|uring)", name)
       }
   }
   ```
4. **Extend dispatch** in `runDude`:
   ```go
   switch resolvedWalker {
   case "linux":
       walker = newLinuxWalker()
   case "uring":
       if !uringWalkerAvailable() {
           // Unreachable on the happy path — resolveWalker rejects above.
           err := fmt.Errorf("--walker=uring is not built into this binary")
           close(sink)
           <-reducerDone
           if prog != nil { prog.Stop() }
           cw.Errf("%s", err.Error())
           return &exitCodeError{code: 1, err: err}
       }
       walker = newUringWalker()
   case "stdlib":
       walker = stdlib.NewWalker()
   default:
       // (same internal-error sink-close + reducer-drain ritual as Phase 4)
   }
   ```

**Test additions in `cmd/dude/main_test.go`** (build-tag-agnostic):

- `TestIoUringFlagParses` — `--io-uring` registers and parses.
- `TestIoUringInvalidCombo` — `--walker=stdlib --io-uring` exits 1 with the documented error.
- `TestIoUringNonLinux` — `--io-uring` on non-linux exits 1 (covered via `resolve_walker_test.go`'s runtime.GOOS routing).

**Test additions in `cmd/dude/resolve_walker_test.go`** (no build tag; runs on every GOOS):

- Table-driven cases covering: `(--walker, --io-uring) ∈ {auto, linux, stdlib, uring} × {false, true}` against runtime.GOOS expectations and `uringWalkerAvailable()` expectations.

### 4.15 `cmd/dude/e2e_test.go` (M5 — extend conformance matrix)

Phase 4 added 7 cross-walker tests + parameterization. Phase 5 extends each to cover the third walker. The pattern:

- `TestE2E_WalkerConformance` — adds `uring` to the walker set (gated by `urinngAvailable()` runtime check + `testing.Short()` skip). Goes from 16×2=32 to 16×3=48 assertions.
- `TestE2E_WalkerConformanceCanonical` — 16×3=48 canonical-form assertions.
- `TestE2E_WalkerConformanceMatrix` — 16×13×3=624 cross-walker assertions; 3 walker pairs (linux↔stdlib, uring↔stdlib, uring↔linux) — each pair is a separate t.Run subtest so a failure points to the right pair.
- `TestE2E_WalkerConformanceTraversalFlags` — 9 combos × 16 fixtures × 3 walkers = 432 assertions.
- `TestE2E_WalkerLinuxBitIdentityRerun` — parametrize to also rerun under `uring`; goes from 1×2=2 to 1×3=3 walker reruns.
- `TestE2E_WalkerAutoDefault` — unchanged in spirit; adds `--io-uring` opt-in assertion: `dude --io-uring` produces byte-identical stable-subset JSON to `dude --walker=linux` on linux.
- `TestE2E_WalkerInvalidExits1` — adds `--walker=stdlib --io-uring` to the invalid set.

New test:

- `TestE2E_UringFallback` — uses an env var (`DUDE_FORCE_URING_PROBE_FAIL=1`, honored ONLY in test builds via a per-package `init`-tagged seam in `internal/walk/uring`) to inject Probe failure. Asserts: `dude --io-uring --json /tmp` produces output byte-identical to `dude --walker=linux --json /tmp` (stable-subset). The verbose log includes one "io_uring unavailable" line. **Skipped on non-uring builds.**

All gated with `runtime.GOOS == "linux"` + uringAvailable() runtime check + `testing.Short()` skip on the heavy matrix tests.

### 4.16 `bench/walker_bench_test.go` (M5 — extend)

Add `BenchmarkWalkerUring`. Build-tagged `//go:build linux && benchwalk && uring` (the triple of all three). Mirrors `BenchmarkWalkerLinux`'s structure exactly.

```go
//go:build linux && benchwalk && uring

func BenchmarkWalkerUring(b *testing.B) {
    root := benchTree(b)
    rs := buildRootSpec(b, root)
    w := uring.NewWalker(linux.NewWalker())
    benchWalker(b, w, rs)
}
```

The Phase 4 `benchWalker` helper takes a `walk.Walker` — no shape change. The bench is opt-in (not run by CI) and produces wall-clock + allocs/op via `b.ReportAllocs()`.

### 4.17 `internal/walk/doc.go` (M3 — doc update)

```go
// Package walk hosts filesystem-walker implementations:
//   - stdlib    (Phase 1, all OSes): os.ReadDir + os.Lstat
//   - linux     (Phase 4, //go:build linux): unix.Getdents + unix.Statx
//   - uring     (Phase 5, //go:build linux && uring): batched IORING_OP_STATX
//   - lxshared  (Phase 5, //go:build linux): pure-fn helpers shared by linux + uring
//
// The Walker interface lives here; per-WalkRoot scheduling primitives
// live in walk/coord. SPEC.md § 6.2 and § 6.3.
package walk
```

### 4.18 `CHANGELOG.md` (M6)

Append a Phase 5 section. Mirror Phase 4's CHANGELOG voice. Two templates — pick the right one based on the M6 decision-gate outcome (§ 5 M6 below).

**Outcome A (ship):**

```markdown
## Phase 5 — io_uring batched statx (released)

- `internal/walk/uring`: Linux-only walker built on `io_uring` with batched
  `IORING_OP_STATX` submission (256-entry batches per directory).
  Replaces synchronous `unix.Statx` per dirent with one
  `io_uring_enter` round-trip per batch.
- `internal/iouring`: minimal io_uring wrapper (~400 LOC) built directly
  on `golang.org/x/sys/unix`. No third-party dep.
- `internal/walk/lxshared`: extracted pure-fn helpers shared between
  the linux and uring walkers. The linux walker's behavior is
  byte-identical before and after the extraction.
- `--io-uring` and `--walker=uring` CLI flags. Opt-in only; `--walker=auto`
  still picks `linux` on linux. `--io-uring` requires a `-tags=uring`
  build; without the tag, the flag exits 1 at validation time. With the
  tag, a runtime kernel probe falls back silently to the linux walker
  if io_uring is unavailable (pre-5.6 kernel, or seccomp-blocked).
- Cross-walker conformance: every fixture × every Phase 3 13-combo
  produces byte-identical stable-subset JSON under all three walkers
  (624 cross-walker assertions per CI run, linux-only).
- Tracked performance goals (not gated; recorded in
  `bench/BENCHMARKS.md`):
  - vs `du -sh` warm: ~5–8×
  - vs `du -sh` cold: ~2–3×
  - vs `--walker=linux` warm: ~1.4–2×
```

**Outcome B (kept but not recommended):**

```markdown
## Phase 5 — io_uring batched statx (available, not recommended)

- `internal/walk/uring` shipped with `--io-uring` / `--walker=uring`
  opt-in, but the Phase 5 bench on the SPEC § 12 reference dataset
  did NOT meet the tracked-goal speedup over the Phase 4 linux walker
  (measured X.Yx; tracked goal was ≥1.4x). The walker is byte-identical
  to the linux walker (passes the 624-assertion cross-walker matrix)
  and is preserved in-tree for future revisits, but the linux walker
  remains the recommended default on linux.
- All other Phase 5 deliverables (lxshared extraction, iouring
  package, CLI surface, conformance tests, bench harness) ship as
  documented.
```

The decision-gate outcome is determined at M6 by running the bench on the operator's dedicated bench host (SPEC § 12). The exact numbers go into `bench/BENCHMARKS.md`.

---

## 5. Tasks (ordered into buildable milestones)

Each milestone is one commit; `make build fmt-check tidy-check vet test race lint` must pass at every milestone boundary. **From M2 onward, all `make` targets are run twice**: with the default tag set, and with `-tags=uring`.

### Milestone 1 — Extract `internal/walk/lxshared` + `ParseDirents` API redesign

- Create `internal/walk/lxshared/{doc.go, dirent.go, statx.go, classify.go}` and the matching `*_test.go` files.
- Move files and apply the export-rename sweep listed in § 4.1, INCLUDING the new exports: `ValidateStatxMask` (extracted from `linux/statx.go`'s existing `validateStatxMask` helper).
- **Redesign `ParseDirents`** per § 1's "ParseDirents API redesign" bullet: new signature `(records, bytesConsumed int, err error)`; yield-false returns `(records, bytesConsumed, nil)` (NO `io.EOF` sentinel). Update `internal/walk/linux/walker.go`'s callsite to the new signature and drop the `!errors.Is(perr, io.EOF)` guard. Add the three new `TestParseDirents_*` tests in `lxshared/dirent_test.go`.
- Update `internal/walk/linux/{getdents.go, statx.go, walker.go, walker_test.go, walker_edge_test.go}` to import `internal/walk/lxshared` and call its exported symbols.
- Run the Phase 4 cross-walker matrix (`TestE2E_WalkerConformanceMatrix`) under stdlib + linux: byte-identical to pre-M1 baseline. **Regression gate.**
- Verify: `make test race`. Smoke: `go test ./internal/walk/lxshared -race`; `go test ./internal/walk/linux -race`; the Phase 4 e2e suite passes; `./dude --walker=linux /tmp` unchanged.

### Milestone 2 — `internal/iouring` primitives

- `internal/iouring/{doc.go, ring.go, statx.go, reap.go, probe.go, ring_test.go}` per § 4.3–4.8.
- All files `//go:build linux && uring`.
- Constants exposed: `StatxBatchSize = 256` (also exported for the walker's per-worker array sizing).
- No CLI changes yet. The uring walker doesn't exist yet — this milestone is the substrate only.
- Verify: `go test -tags=uring -race ./internal/iouring/...` passes; `go test ./internal/iouring/...` (no tag) skips the package entirely (build-tag isolation); `make race` (no tag) passes (no compile failures from the new package); `make race URINGTAGS=uring` passes.
- Smoke: a one-shot main_test that uses `iouring.New(256)`, submits one statx SQE for `/tmp`, reaps the CQE, asserts `Res == 0`.

### Milestone 3 — `internal/walk/uring` walker

- Create `internal/walk/uring/{doc.go, walker.go, walker_test.go}` per § 4.9–4.11.
- The walker imports `internal/iouring`, `internal/walk/lxshared`, `internal/walk/coord`.
- Walker satisfies `walk.Walker` (incl. all four Set*Reporter methods).
- `NewWalker(fallback walk.Walker)` constructor signature.
- Per-worker batched-statx loop per § 4.10.
- 8 unit tests per § 4.11; all pass under `-tags=uring -race`.
- **The CLI does NOT yet route through the uring walker** — `--io-uring` doesn't exist yet. The uring walker is gated behind its unit tests only at this milestone.
- Verify: `go test -tags=uring -race ./internal/walk/uring/...` passes; `make race` (no tag) passes; the Phase 4 + Phase 5 M1 tests still pass under both tag settings.

### Milestone 4 — `--io-uring` flag + dispatch + walker_uring_*.go pair

- Create `cmd/dude/walker_uring.go` (`//go:build linux && uring`) per § 4.12.
- Create `cmd/dude/walker_uring_disabled.go` (`//go:build !linux || !uring`) per § 4.13.
- Update `cmd/dude/main.go` per § 4.14: register `--io-uring`; extend `--walker` valid set; widen `resolveWalker(name, ioUring)` signature; extend the dispatch switch.
- Extend `cmd/dude/main_test.go` and `cmd/dude/resolve_walker_test.go` per § 4.14.
- Smoke: `./dude --io-uring /tmp` works on a `-tags=uring` linux build; `./dude --walker=uring /tmp` works on the same; `./dude --io-uring /tmp` on a no-tag build exits 1 with the documented error; `./dude --walker=stdlib --io-uring /tmp` exits 1.
- Verify: `make race` and `make race URINGTAGS=uring` both pass; `./dude --help | grep -E '(walker|io-uring)'` lists both flags in the right section.

### Milestone 5 — Cross-walker conformance E2E + bench harness

Extend the Phase 4 conformance tests to cover the third walker:

- `TestE2E_WalkerConformance` — add the uring walker (gated runtime check).
- `TestE2E_WalkerConformanceCanonical` — same extension.
- `TestE2E_WalkerConformanceMatrix` — 16 × 13 × 3 = 624 cross-walker assertions; 3 walker-pair t.Run subtests.
- `TestE2E_WalkerConformanceTraversalFlags` — 9 × 16 × 3 = 432 cross-walker assertions.
- `TestE2E_WalkerLinuxBitIdentityRerun` — parametrize to include uring (1 × 1 × 10 reruns × 3 walkers).
- `TestE2E_WalkerAutoDefault` — assert `dude --io-uring` ≡ `dude --walker=linux` (stable-subset) and document that `auto` does NOT pick uring.
- `TestE2E_WalkerInvalidExits1` — add `--walker=stdlib --io-uring` to the invalid-combo set.
- New: `TestE2E_UringFallback` — inject Probe-fail via test seam (package-private `probeFn` var in `internal/walk/uring`); assert byte-identical fallback output + one verbose log line.
- Extend `bench/walker_bench_test.go` with `BenchmarkWalkerUring` per § 4.16 (`//go:build linux && benchwalk && uring`).
- Verify: `make race URINGTAGS=uring` passes; `go test -tags=uring -run TestE2E_Walker ./cmd/dude -race` passes; `go test -tags=benchwalk,uring -bench=BenchmarkWalker -benchmem ./bench/...` runs all three benchmarks without crashing (smoke; not a perf gate).

### Milestone 6 — Decision gate + polish + CHANGELOG

The decision gate. M5 has locked in conformance; M6 evaluates performance.

1. **Bench on reference dataset** — operator runs the bench harness on a dedicated bench host with the SPEC § 12 reference dataset (~1M files in ~50k dirs, ~50 GiB, local SSD). Records three numbers: `du -sh`, `dude --walker=linux`, `dude --walker=uring` (warm + cold). Numbers go into a new file `bench/BENCHMARKS.md`.
2. **Decision** — compute the ratio `linux_wall / uring_wall` (warm).
   - If ≥ **1.4×** → **Outcome A (ship)**. The win is real, not measurement noise.
   - Else → **Outcome B (kept but not recommended)**. The CHANGELOG documents the outcome explicitly; `--io-uring` remains available; `--help` for `--io-uring` carries a clarifying note: `Use io_uring batched statx (Linux only; --tags=uring required; not recommended -- see bench/BENCHMARKS.md)`.
3. **CHANGELOG.md** — append the Phase 5 section per § 4.18 (Outcome A or B template).
4. **AIDEV grep** — `grep -rn 'AIDEV-' .` to confirm anchors are accurate, no stale references to the linux walker's old in-package symbols.
5. **`./dude --help` review** — confirm `--io-uring` is listed in the Performance section per SPEC § 5; `--walker=uring` is mentioned in the help text for `--walker`.
6. **CI green verification** — operator pushes the branch; GitHub Actions exercises both tag settings on linux; macOS runner exercises only no-tag (uring is linux-only).

---

## 6. Definition of Done

Each item must hold:

- [ ] `make build` produces `./dude` with `--io-uring` listed in `--help` alongside `--walker` and the Phase 1+2+3+4 flags. `--help` for `--walker` mentions `uring` as a valid value.
- [ ] `make build URINGTAGS=uring` produces a `./dude` with the uring backend compiled in; `./dude --io-uring /tmp` works.
- [ ] `make fmt-check tidy-check vet test race lint` pass (no tag).
- [ ] `make fmt-check tidy-check vet test race lint URINGTAGS=uring` pass (with tag).
- [ ] Every Phase 1, 2, 3, and 4 fixture **still** passes `Oracle.Predict` round-trip in disk and apparent modes under `--walker=stdlib`, `--walker=linux`, AND `--walker=uring` (the third only with `-tags=uring`). Phase 5 must not regress earlier phases.
- [ ] **`internal/walk/lxshared` extraction**: the linux walker's behavior is byte-identical before and after M1 (verified by running the Phase 4 cross-walker matrix and diffing against the pre-M1 baseline).
- [ ] **`internal/iouring` package** exists, build-tagged `//go:build linux && uring`. `go vet -tags=uring ./...` clean on linux.
- [ ] **`internal/iouring.Ring` lifecycle**: `New(256)` succeeds on a kernel with io_uring; `Close()` releases the kernel rings and the fd (verified by file-descriptor count in a tight loop).
- [ ] **`internal/iouring.SubmitStatxBatch`** correctly prepares N SQEs, calls `io_uring_enter` with `toSubmit=N minComplete=N flags=IORING_ENTER_GETEVENTS` (blocking submit-and-wait), and returns only after all N CQEs are reapable. Verified by source review (single syscall, no separate submit/wait path).
- [ ] **`internal/iouring.Probe()` verifies BOTH `io_uring_setup` AND `IORING_OP_STATX`** — submits one real statx SQE against `AT_FDCWD + "/"` and inspects the CQE's `Res`. Returns `false` on `-EINVAL` / `-EOPNOTSUPP` from the probe SQE, on `io_uring_setup` failure, OR on any other CQE error. Tested via seam: `TestWalker_FallbackOnStatxOpUnsupported` simulates `-EINVAL` from the probe SQE and verifies the walker falls back to the linux walker (NOT proceeds with per-entry error accumulation).
- [ ] **Per-CQE statx mask validation**: every CQE with `Res == 0` runs through `lxshared.ValidateStatxMask` before classification. A CQE with `Res == 0` AND insufficient `Mask` bits routes through `classifyMetadataErr` (default branch → `Other++`) and is excluded from the DirBatch. Tested by `TestWalker_PerCqeStatxMaskValidation`.
- [ ] **Heap-allocated kernel-shared buffers**: `pathBufs`, `statxOut`, `reqBuf`, `dbuf` are constructed via `make([]T, statxBatchSize)` in `workerLoop`, NOT declared as local-variable arrays. Reachable from the worker goroutine's local frame for the full ring lifetime. Tested by `TestWalker_BufferLifetimeOnHeap`.
- [ ] **`internal/walk/lxshared.ParseDirents` redesigned signature**: returns `(records int, bytesConsumed int, err error)`; yield-false returns nil error (no more `io.EOF` sentinel). Tested by `TestParseDirents_BatchedConsumption`, `TestParseDirents_YieldFalseHasNoEOF`, `TestParseDirents_MalformedReturnsConsumedOffset`. The linux walker's `processJob` updates to the new signature; its existing tests still pass.
- [ ] **`internal/walk/lxshared.ValidateStatxMask` extracted** from `internal/walk/linux/statx.go`; both walkers call it (linux walker on every synchronous statx; uring walker on every successful CQE).
- [ ] **ABI structs defined in `internal/iouring`**: `IoUringParams`, `IoSqringOffsets`, `IoCqringOffsets`, `IoUringSqe`, `IoUringCqe`, opcode/flag/offset constants. NOT importing `unix.IoUringParams` / `unix.IoUringSetup` / `unix.IoUringEnter` / `unix.IORING_*` (not exported by `x/sys v0.45.0`). Syscalls invoked via `unix.Syscall6(unix.SYS_IO_URING_SETUP, ...)` / `unix.Syscall6(unix.SYS_IO_URING_ENTER, ...)`.
- [ ] **`internal/walk/uring` package** exists, build-tagged `//go:build linux && uring`. `uring.NewWalker(linux.NewWalker())` returns a `*Walker` that satisfies the `walk.Walker` interface (including the four callback setters).
- [ ] **Batched `IORING_OP_STATX`**: the uring walker's per-job loop submits one batch of up to 256 SQEs per `parseDirents` chunk; reaps all CQEs before classifying. Verified by source review (per-worker `pathBufs`, `statxOut`, `reqBuf` arrays are allocated once in `workerLoop` and reused).
- [ ] **Per-worker Ring**: `iouring.Ring` is allocated **once per worker** (in `workerLoop`'s preamble); `defer ring.Close()` on worker exit. No `sync.Pool`, no cross-worker sharing. Verified by source review.
- [ ] **Runtime kernel probe with silent fallback**: when `iouring.Probe()` returns false at `WalkRoot` start, the walker delegates to the fallback walker for the rest of `WalkRoot`. Exactly one `verbose` log line per `WalkRoot` (NOT per worker, NOT per dir). Verified by `TestE2E_UringFallback`.
- [ ] **Build-tag gating, explicit on absence**: `./dude --io-uring /tmp` on a no-tag build exits 1 with `--io-uring requires the uring backend; rebuild with -tags=uring`. `./dude --walker=uring /tmp` on a no-tag build exits 1 with the same message. (NOT silent fallback — silent fallback is reserved for runtime kernel probe.)
- [ ] **`--io-uring` flag**: registered always (so `--help` always lists it). Default false. Setting it implies `--walker=uring`. `--walker=stdlib --io-uring` exits 1 at validation. `--walker=auto --io-uring` → `uring` on linux, exits 1 elsewhere.
- [ ] **`--walker=uring`**: extends the Phase 4 valid set to `{auto, linux, stdlib, uring}`. Equivalent to `--io-uring`. Resolution: `auto` does NOT pick `uring` by default — opt-in only.
- [ ] **`uringWalkerAvailable()`** matches `runtime.GOOS == "linux" && buildTag("uring")`. The `internal/walk/uring` package is NOT imported on non-uring builds (verified by `go list -deps ./cmd/dude` not including `internal/walk/uring` without `-tags=uring`).
- [ ] **Cross-walker conformance** (the headline DoD item): for every fixture and every Phase 3 bit-identity combo, all three walkers produce **byte-identical stable-subset JSON** (post-`render.StripVolatile`). 16 fixtures × 13 combos × 3 walker pairs = **624 cross-walker assertions**; linux-only-with-tag (`testing.Short()` and `runtime.GOOS == "linux"` and `uringAvailable()` gates).
- [ ] **Phase 4 cross-walker matrix still passes** under all three walkers independently (16 × 13 × 10 reruns = 2,080 invocations per walker; 6,240 total).
- [ ] **Traversal-flags matrix extension**: `TestE2E_WalkerConformanceTraversalFlags` runs all 9 combos × 16 fixtures × 3 walker pairs = 432 cross-walker assertions.
- [ ] **`--io-uring` default behavior**: on a linux+uring build, `dude --io-uring --json /tmp` and `dude --walker=linux --json /tmp` produce byte-identical stable-subset JSON.
- [ ] **Cancellation under `uring`**: SIGINT mid-walk → exit 2 + `(interrupted)` footer + `goleak.VerifyNone(t)` clean. The walker checks cancellation BETWEEN batches (not mid-batch); a batch in flight always completes. This matches Phase 4's existing carve-out (`SPEC § 7`: "a syscall already in the kernel cannot be ctx-cancelled"). Tested via `TestWalker_Cancellation` in `internal/walk/uring/walker_test.go` AND via the end-to-end E2E cancellation test.
- [ ] **Error path parity**: every error class (root EACCES, root ENOENT, root other I/O, non-root EACCES open, non-root mid-readdir EACCES, ENOENT race, broken `-L` symlink, `-L` cycle, malformed dirent) produces the same `DirBatch` shape and same error counts under uring as under linux. Tested per error class in `internal/walk/uring/walker_test.go`.
- [ ] **Per-CQE error routing**: a CQE with `Res < 0` (kernel-side statx failure) is routed through the same `classifyMetadataErr` helper as the linux walker. Tested by mocking a CQE-error response via a test seam.
- [ ] **`-L` / `-x` / `-l` semantics identical** under all three walkers. Confirmed **explicitly** by `TestE2E_WalkerConformanceTraversalFlags`.
- [ ] **Per-entry allocation in the hot path no worse than the linux walker**: `BenchmarkWalkerUring`'s `allocs/op` figure is at most the linux walker's allocs/op (the uring walker can't beat it on allocs because it adds the per-batch SQE/CQE state on top of Phase 4's allocations; the goal is "no regression," not "improvement"). Tracked goal, not a CI gate.
- [ ] **Decision gate**: M6's bench on the SPEC § 12 reference dataset produces one of:
  - **Outcome A** (ship): `linux_wall / uring_wall ≥ 1.4` on warm cache. CHANGELOG documents the win. `--io-uring` help text says "recommended for fanout-heavy trees."
  - **Outcome B** (kept but not recommended): `< 1.4`. CHANGELOG documents the outcome explicitly. `--io-uring` help text gains a "not recommended" note pointing at `bench/BENCHMARKS.md`.
- [ ] **Bench harness** (`bench/walker_bench_test.go`) compiles under `-tags=benchwalk,uring linux` and runs without crashing on a small (10k file) tree. The Phase 4 `BenchmarkWalkerStdlib` / `BenchmarkWalkerLinux` are unaffected.
- [ ] **`bench/BENCHMARKS.md`** exists, records the M6 reference-dataset numbers, references the Outcome A/B decision.
- [ ] **macos / non-linux build** still compiles: `GOOS=darwin go build ./...` succeeds; `GOOS=darwin go build -tags=uring ./...` succeeds (uring is `!linux`-excluded, so the tag is a no-op on darwin); `GOOS=windows go build ./...` succeeds.
- [ ] **Fuzz tests** still clean (unchanged from Phase 3+4 — the new walker doesn't change the formatter / JSON renderer): `go test -fuzz=FuzzStripVolatile -fuzztime=10s ./internal/render`, `go test -fuzz=FuzzJSONRender -fuzztime=10s ./internal/render`, `go test -fuzz=FuzzFormat -fuzztime=10s ./internal/units`.
- [ ] **`--version` / `--help` / all Phase 1+2+3+4 flags still work** (regression check). `--help` lists `--io-uring` in the right section (Performance, per SPEC § 5).
- [ ] CHANGELOG updated (Outcome A or B); `PHASE_5.md` remains in repo (`git ls-files` shows it).
- [ ] CI workflow green; both tag settings exercised on linux runner; macOS runner exercises only no-tag.

---

## 7. Out of scope (explicitly)

- Anything listed in § 1 "Out of scope".
- Batched `IORING_OP_GETDENTS` — kernel doesn't usefully parallelize multiple `getdents` on the same dirfd; cross-dirfd batching is out of scope (would require a per-WalkRoot coordinator redesign).
- `IORING_REGISTER_FILES` / fixed file table — premature.
- `IORING_OP_OPENAT` batching — opens amortized over many entries.
- Polled mode (`IORING_SETUP_IOPOLL`, `IORING_SETUP_SQPOLL`) — needs CAP_SYS_NICE / busy-loops a kernel thread; wrong for a CLI tool.
- Multi-shot SQEs — `IORING_OP_STATX` is single-shot.
- Vendoring a third-party io_uring library — `internal/iouring` ships in-tree at ~400 LOC.
- Replacing the linux walker — uring is additive, not a replacement.
- `AT_STATX_DONT_SYNC` — would skew accounting; keep `AT_STATX_SYNC_AS_STAT` for parity.
- Restoring `-h, --human` shorthand binding.
- Aggregator / reducer changes — Phase 5 is walker-only.
- macOS / Windows fast path.
- `meta.walker = "uring"` field in user-facing JSON — in-test only (matches Phase 4).
- Recording perf numbers as CI gates — SPEC § 12 explicitly says "tracked goals, not CI gates."

---

## 8. Anchor comments

Hot paths in Phase 5 that warrant `AIDEV-NOTE:`:

- `internal/walk/lxshared/*.go` — extracted from `internal/walk/linux/` in M1; the linux walker's behavior is byte-identical before and after; cross-walker contract for both linux and uring walkers; pure functions only — walker-receiver methods stay per-walker; `ParseDirents` has the M1 batch-resumption API (`bytesConsumed` return, no more `io.EOF` sentinel on yield-false); `ValidateStatxMask` is called by both walkers (linux: synchronous statx; uring: per successful CQE).
- `internal/iouring/ring.go` — ABI structs (`IoUringParams`, `IoSqringOffsets`, `IoCqringOffsets`, `IoUringSqe`, `IoUringCqe`) mirrored locally because `x/sys v0.45.0` doesn't export them; syscalls via `unix.Syscall6(SYS_IO_URING_SETUP, …)` / `unix.Syscall6(SYS_IO_URING_ENTER, …)`; three-mmap dance (SQ ring, CQ ring, SQE array); kernel-ABI atomics for SQ/CQ head/tail updates; lifecycle is per-worker (one Ring per worker for the worker's lifetime); NOT safe for concurrent use; ring depth = 256 (power-of-two requirement + amortized syscall-cost tradeoff).
- `internal/iouring/statx.go` — `SubmitStatxBatch` is BLOCKING (combines submit + wait via `IORING_ENTER_GETEVENTS` with `minComplete = len(reqs)`); the kernel holds no async pointer references into our buffers after the syscall returns, which is what makes the per-worker heap buffers (pathBufs / statxOut) safe without `runtime.Pinner`; per-SQE `UserData` is the batch-local index for caller-side matching.
- `internal/iouring/reap.go` — CQE order is NOT submission order; matching via `UserData`; atomic CQ head/tail walk.
- `internal/iouring/probe.go` — verifies BOTH `io_uring_setup` AND the `IORING_OP_STATX` opcode (submits one real statx SQE against `AT_FDCWD + "/"` and inspects `CQE.Res`); returns false on any negative `Res`, on setup failure, on EPERM under seccomp, etc.; called once per `WalkRoot` at start; load-bearing for correctness — a kernel with io_uring but without IORING_OP_STATX would silently produce zero-byte accounting if the probe didn't catch it.
- `internal/walk/uring/walker.go` — control flow is byte-for-byte the same as `linux.Walker`; per-entry classification logic runs PER CQE; `ValidateStatxMask` runs on every successful CQE before classification (else a kernel that clears mask bits would silently undercount); `-L` follow is synchronous (via `lxshared.StatAt`), not batched; **cancellation is checked BETWEEN batches, NOT mid-batch** — `SubmitStatxBatch` is blocking, so abandoning mid-batch would race the kernel's writes into our buffers against ring teardown (UAF); per-worker batch arrays (`pathBufs`, `statxOut`, `reqBuf`, `dbuf`) are heap-allocated via `make()` so they survive goroutine stack growth; Probe-fail at `WalkRoot` start triggers silent fallback to the fallback walker; mid-walk Ring failures (e.g. ENOMEM) are root-fatal (no mid-walk fallback because that would interleave two walkers' batches); ParseDirents M1 API: closure-captured `batchFull bool` flag distinguishes "stop because batch full" from "stop because cancelled."
- `cmd/dude/walker_uring.go` / `walker_uring_disabled.go` — build-tag wall around `internal/walk/uring` import; `uringWalkerAvailable()` is the runtime guard; the no-tag constructor returns `nil` (callers MUST check first; in practice `resolveWalker` is the user-facing gate).
- `cmd/dude/main.go` — `resolveWalker(name, ioUring)` handles all `(--walker, --io-uring)` combinations; `auto` does NOT pick uring (must opt in); `--walker=stdlib --io-uring` is rejected at validation.

Grep with `grep -rn "AIDEV-" .` before any work in those areas.

---

## 9. Verification commands (final pass)

After Milestone 6, run these in order. All should succeed on a linux host with both tag settings. URING-ONLY steps are marked.

```sh
# Hygiene (no tag)
make fmt-check
make tidy-check
make vet
make lint

# Hygiene (with tag)
make vet URINGTAGS=uring
make lint URINGTAGS=uring

# Build & full test matrix (no tag)
make build && ls -la ./dude
make test
make race

# Build & full test matrix (with tag)
make build URINGTAGS=uring && ls -la ./dude
make test URINGTAGS=uring
make race URINGTAGS=uring

# Unit-level sanity
./dude --version
./dude --help | grep -E -- '--(io-uring|walker)'
# Expect: --io-uring listed in Performance; --walker mentions uring

# Walker selection (no tag)
./dude --walker=stdlib /tmp
./dude --walker=linux /tmp
./dude --io-uring /tmp; echo $?               # expect: exit 1 (uring not built in)
./dude --walker=uring /tmp; echo $?           # expect: exit 1 (uring not built in)
./dude --walker=stdlib --io-uring /tmp; echo $? # expect: exit 1 (invalid combo)

# Walker selection (with tag) — URING-ONLY
./dude-uring --io-uring /tmp                  # expect: works
./dude-uring --walker=uring /tmp              # expect: works (same as --io-uring)
./dude-uring --walker=linux --io-uring /tmp   # expect: works (--io-uring overrides to uring)
./dude-uring --walker=auto --io-uring /tmp    # expect: works
./dude-uring --walker=auto /tmp               # expect: linux (auto does NOT pick uring)

# Cross-walker JSON byte-identity (URING-ONLY)
./dude-uring --walker=stdlib --json /tmp > /tmp/dude.stdlib.json
./dude-uring --walker=linux  --json /tmp > /tmp/dude.linux.json
./dude-uring --walker=uring  --json /tmp > /tmp/dude.uring.json
diff <(jq 'del(.started_at, .elapsed_ms)' /tmp/dude.stdlib.json) \
     <(jq 'del(.started_at, .elapsed_ms)' /tmp/dude.linux.json)
diff <(jq 'del(.started_at, .elapsed_ms)' /tmp/dude.linux.json) \
     <(jq 'del(.started_at, .elapsed_ms)' /tmp/dude.uring.json)
# Expect: no diffs. Stable-subset JSON is byte-identical across all three walkers.

# Cross-walker bit-identity across the Phase 3 13-combo matrix × 3 walkers (URING-ONLY)
for combo in '' '--bytes' '--apparent-size' '--bytes --apparent-size' \
             '--shallow' '--si' '--sort=name' '--sort=count' '--reverse' \
             '--sort=name --reverse' \
             '--bars' '--tree --depth=3' '--histo=all'; do
    for w in stdlib linux uring; do
        # shellcheck disable=SC2086
        ./dude-uring --walker=$w --json $combo /var/log > "/tmp/x.$w.${combo// /_}.json"
    done
    diff <(jq 'del(.started_at, .elapsed_ms)' "/tmp/x.stdlib.${combo// /_}.json") \
         <(jq 'del(.started_at, .elapsed_ms)' "/tmp/x.linux.${combo// /_}.json") \
         || { echo "combo=$combo stdlib<>linux"; exit 1; }
    diff <(jq 'del(.started_at, .elapsed_ms)' "/tmp/x.linux.${combo// /_}.json") \
         <(jq 'del(.started_at, .elapsed_ms)' "/tmp/x.uring.${combo// /_}.json") \
         || { echo "combo=$combo linux<>uring"; exit 1; }
done

# Conformance E2E (URING-ONLY)
go test -tags=uring -run TestE2E_Walker -v ./cmd/dude

# Cancellation under uring (URING-ONLY)
( ./dude-uring --io-uring --tree /home & PID=$!; sleep 0.2; kill -INT $PID; wait $PID; echo "exit=$?" ) \
    | grep -q "exit=2"

# goleak under uring walker (URING-ONLY)
go test -tags=uring -race -run TestWalker_Cancellation -v ./internal/walk/uring

# Probe-fallback path (URING-ONLY)
DUDE_FORCE_URING_PROBE_FAIL=1 ./dude-uring --io-uring --verbose --json /tmp 2>&1 \
    | grep -q 'io_uring unavailable'

# Fuzz tests (unchanged from Phase 4)
go test -fuzz=FuzzStripVolatile -fuzztime=10s ./internal/render
go test -fuzz=FuzzJSONRender    -fuzztime=10s ./internal/render
go test -fuzz=FuzzFormat        -fuzztime=10s ./internal/units

# Cross-platform build smoke
GOOS=darwin  go build ./...
GOOS=darwin  go build -tags=uring ./...     # expect: uring excluded via build tag; succeeds
GOOS=windows go build ./...

# Benchmarks (URING-ONLY, manual; not CI)
go test -tags=benchwalk,uring -bench=BenchmarkWalker -benchmem ./bench/...
# Records numbers; M6 decision gate consumes them.

# CI (push the branch)
git push origin <branch>
# Then verify the GitHub Actions run is green on linux (both tag settings) AND macos.
```

If all of the above passes, Phase 5 is done — either Outcome A (ship) or Outcome B (kept but not recommended) per the M6 decision gate. Proceed to drafting PHASE_6.md only if SPEC § 13 calls for one.
