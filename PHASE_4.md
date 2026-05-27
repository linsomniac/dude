# Phase 4 — Linux fast path (`getdents64` + `statx`)

> **Purpose:** Phase 1 shipped a portable `os.ReadDir` + `os.Lstat` walker (`internal/walk/stdlib`). Phase 2 made it `du`-flag-equivalent; Phase 3 added analytics. Phase 4 is the **performance milestone**: a Linux-only walker that reads raw `linux_dirent64` records via `unix.Getdents` directly into a reusable buffer, and gets entry metadata via `unix.Statx` with a minimal field mask (`STATX_BASIC_STATS | STATX_BLOCKS`). It plugs in behind a new `--walker=auto|linux|stdlib` flag — `auto` selects `linux` on `runtime.GOOS == "linux"` and `stdlib` everywhere else.
> **Reference:** [SPEC.md § 13](./SPEC.md) Phase 4 row, plus § 6.3 ("Walker implementations" — linux uses `unix.Getdents` directly into a reusable buffer; `unix.Statx` with `STATX_BASIC_STATS|STATX_BLOCKS` requesting only used fields. Phase 4 win comes from avoiding Go `DirEntry` allocation and minimizing the statx field mask, *not* from skipping statx.), § 5 (`--walker=auto|linux|stdlib` flag), § 6.2 (the walker contract Phase 4 must reimplement against — the same coordinator, the same emit-before-push / AddInFlight-before-Push invariants, the same per-job error classification), § 11.3 ("both `stdlib` and `linux` produce the same **normalized JSON** (`--json --bytes --apparent-size` sorted by path) for the same input. We do not compare raw event streams"), § 12 (tracked perf goals: ~3–5× warm cache, ~1.5–2× cold cache), § 14 (`golang.org/x/sys/unix` is the Phase 4 dependency).
> **Definition of Done:** see § 6 below.

---

## 1. Scope

In scope (Phase 4 must ship all of these):

- **`internal/walk/linux` package** (`//go:build linux`) — a sibling implementation of the `walk.Walker` interface (`internal/walk/walker.go`). Same callback contract as `stdlib.Walker` (SPEC § 6.9 / PHASE_2.md § 4.2.3): `SetPermReporter`, `SetVerboseLogger`, `SetBrokenSymlinkReporter`, `SetCycleReporter`. Same per-job pipeline (SPEC § 6.2 steps 1–6: open → stream → flush at 4096 → final batch → push subdirs). Same error classification (open EACCES → `PermDenied++` + sentinel + `ErrUnreadable: true` non-root or root-abort; mid-readdir EACCES → step 5b; ENOENT → step 5c; etc.). The **only** functional difference is *how* dirents are read and *how* stat data is fetched.
- **Raw `getdents64` dirent loop** — Per-worker reusable `[]byte` buffer (64 KiB; § 4.3 explains the size choice) passed into `unix.Getdents(fd, buf)`. The buffer is parsed in-place into `linux_dirent64` records (`d_ino`, `d_off`, `d_reclen`, `d_type`, `d_name`); no Go `os.DirEntry` allocation per entry. Names are decoded as `string(d_name)` — a single allocation per entry, vs stdlib's two-string-plus-DirEntry-wrapper per entry. **`d_type` is not used by the walker** — `unix.Statx` is called for every entry to retrieve `dev`/`ino`/`nlink`/`blocks`/`size`, and the type bits in `stx_mode` are the authoritative classification source (SPEC § 6.3: "`d_type` from dirents only gives the kind hint — it carries no accounting fields and cannot replace `statx`/`Lstat`"). The parser exposes `d_type` on the `dirent` struct for completeness / possible future use (and so the test seam can inject mixed types); the walker consumer ignores it.
- **`unix.Statx` with minimal field mask** — Every per-entry stat call uses:
  - `mask = STATX_TYPE | STATX_MODE | STATX_NLINK | STATX_INO | STATX_SIZE | STATX_BLOCKS` (the union "what Phase 1+2+3 actually consume" — § 4.4 derives the mask from the existing `statInfo` consumers); this is exactly `STATX_BASIC_STATS | STATX_BLOCKS` minus `STATX_{ATIME,MTIME,CTIME,UID,GID}` (we don't read times or ownership).
  - `flags = unix.AT_STATX_SYNC_AS_STAT | unix.AT_SYMLINK_NOFOLLOW` by default (matches `Lstat` semantics for default-mode operation). Under `-L`, when resolving a target, omit `AT_SYMLINK_NOFOLLOW` (matches `Stat`).
  - Performed `at` the directory's open file descriptor (`dirfd`), with `pathname = d_name`: `unix.Statx(dirfd, name, flags, mask, &statxBuf)`. **Reusable** `unix.Statx_t` (per-worker, zeroed at the call site) so no per-entry struct allocation.
- **Per-worker reusable buffers** — Each worker owns:
  - one `getdentsBuf [64 << 10]byte` (`64 KiB`) for `unix.Getdents`, reused across every directory and every `Getdents` call within a directory;
  - one `statxBuf unix.Statx_t` reused across every entry stat call;
  - a small per-job slice `working []model.Entry` (Phase 1 already does this).
  These are local variables in `workerLoop` — allocated **once per worker** (the worker goroutine's lifetime spans one entire `WalkRoot` call) and reused across every directory the worker processes. Go's escape analysis decides whether they end up on the stack or heap; we only contract that they're allocated once-per-worker, not once-per-dir. No `sync.Pool`, no shared state. The per-entry hot path adds only the unavoidable allocations: one `string(d_name)` per accounted entry and the amortized `[]model.Entry` slice grow (Go's `append` doubles capacity, so amortized O(1) per entry).
- **Shared coordinator** — Extracted from `internal/walk/stdlib/coordinator.go` into a new package `internal/walk/coord/coord.go` at M1, exposed publicly (`coord.Coordinator`, `coord.New`, `coord.AddInFlight`/`Push`/`Pop`/`Done`/`SetRootError`/`RootError`) and consumed by both `stdlib` and `linux` walkers. Internal-only test helpers (`inFlight`, `isCancelled`, `isClosed`, `snapshot`) become `InFlight`/`IsCancelled`/`IsClosed`/`Snapshot` so the moved tests still compile. Stdlib's existing `coordinator_test.go` migrates with the file (now `internal/walk/coord/coord_test.go`). **The migration is invisible at the binary level** — stdlib's behavior is byte-identical before and after M1; the conformance tests in M5 catch any regression.
- **`--walker=auto|linux|stdlib` CLI flag** — Default `auto`. Validation: any value outside `{auto, linux, stdlib}` → exit 1 with `invalid --walker="<v>" (want: auto|linux|stdlib)`. Resolution:
  - `auto` → `linux` on `runtime.GOOS == "linux"`, else `stdlib`. The decision happens at flag-resolution time, not at `WalkRoot` dispatch, so the resolved walker name is stable through the rest of `runDude` (used by any later diagnostic). The resolved walker name does **NOT** appear in user-facing JSON output — that would by itself break stable-subset byte-identity across walkers (§ 4.8 documents `meta.walker` as an in-test diagnostic only, deferred from the user-facing surface).
  - `linux` on non-linux → exit 1 with `--walker=linux is only available on linux (this binary was built for <GOOS>)`. The error fires at flag-validation time, before any walk happens.
  - `stdlib` is always available; selecting it explicitly works on linux too (used by the conformance tests).
- **`cmd/dude/walker_linux.go` / `walker_other.go` pair** — `//go:build linux` and `//go:build !linux`. Both expose `newLinuxWalker() walk.Walker` and `linuxWalkerAvailable() bool`. On linux the constructor returns `linux.NewWalker()`; on non-linux it returns `nil` and `linuxWalkerAvailable()` returns `false`. The CLI's validation in `resolveWalker` (§ 4.8) is the user-facing gate — `--walker=linux` on a non-linux build is rejected before dispatch with a typed error. Keeps the `internal/walk/linux` import out of non-linux builds entirely — matches SPEC § 11.3's "macOS build-only smoke to catch `//go:build linux` mistakes."
- **Conformance tests** — For every Phase 1+2+3 fixture, `dude --walker=linux --json` and `dude --walker=stdlib --json` produce **byte-identical stable-subset JSON** (post-`render.StripVolatile`, which already strips `started_at` / `elapsed_ms` per PHASE_2.md § 4.7). Tested across the **full Phase 3 13-combo bit-identity matrix** under each walker independently, and additionally cross-walker on at least one combo per fixture. **The conformance contract is JSON-level** (per SPEC § 11.3) — we do not compare raw event streams (workers race within a root).
- **Cross-walker bit-identity for `--walker=auto`** — On linux, `auto` is `linux`; therefore on a linux CI runner, `dude --json /tmp` (default walker) is byte-identical (stable-subset) to `dude --walker=linux --json /tmp` and to `dude --walker=stdlib --json /tmp`. The bit-identity matrix's existing entries are run under `linux` (default on linux); a new "stdlib-cross" pass runs the same matrix under `--walker=stdlib` and diffs against the linux-default output.
- **Benchmark harness** (`bench/walker_bench_test.go`, build-tagged `//go:build linux && benchwalk`) — Generates a synthetic tree of N files in M dirs (parametric; defaults to N=10000, M=500 for fast iteration; explicit `BENCH_FILES=1000000 BENCH_DIRS=50000` env override for the SPEC § 12 reference dataset). Times each walker (`stdlib`, `linux`) and `du -sh` against the same tree. Reports wall-clock and `b.ReportAllocs()` numbers in a stable format. **Bench tag** (`benchwalk`) means `go test ./bench/...` doesn't run benchmarks unless `-tags=benchwalk` is added — CI doesn't run them; humans do, on a dedicated host, per SPEC § 12. Numbers are **tracked goals, not gates** (§ 6 DoD makes no `≥3×` claim — only that the bench compiles and runs without crashing).
- **Phase 4 bit-identity matrix extension** — The Phase 3 matrix (13 combos × 16 fixtures × 10 reruns) is now run under **two walkers** (`linux`, `stdlib`) on linux CI; the cross-walker diff is a new assertion (16 fixtures × 13 combos = 208 cross-walker assertions). **Plus** one new combo: `--walker=linux` (default on linux) and `--walker=stdlib` are both tested as "stable across reruns" — gives 14 combos × 16 fixtures × 10 reruns = 2,240 invocations per walker, but the cross-walker assertion is the new structural test.
- **Cancellation under `linux` walker** — SIGINT mid-walk → exit 2 + `(interrupted)` footer + goleak clean, exactly as Phase 1+2+3 demand for stdlib. The linux walker MUST use the same `walkCtx`-derive + `select { case sink <- batch: case <-walkCtx.Done(): }` send pattern; any Linux-syscall-in-flight worker may stall (SPEC § 7 caveat: "a syscall already in the kernel cannot be `ctx`-cancelled"), but no goroutine leaks once the worker returns.
- **`-L` / `-x` / `-l` semantics** — Identical to stdlib (PHASE_2.md § 4.2.3 / § 4.2.4): `-L` resolves a target via a second `Statx` with `flags = AT_STATX_SYNC_AS_STAT` (no `AT_SYMLINK_NOFOLLOW`); broken-symlink → `Other++` + `brokenSym` callback; cycle → silent skip + `cycleLog` callback; `-x` filters directories whose resolved `dev != rootDev`; `-l` is a reducer concern (walker emits raw entries either way).
- **CHANGELOG entry** for Phase 4 — released or in-progress per M6.

Out of scope (Phase 5 or later):

- **io_uring** walker (`internal/walk/uring` with `//go:build linux && uring`) — **Phase 5**.
- **Optimized inode-tracking fast path** (SPEC § 15: skip leaf tracking when `nlink == 1` AND no `-L` AND CLI-verified non-overlapping roots). Phase 4 ships the raw-throughput win; the memory/CPU win from this optimization is a separate change.
- **Per-component `..` existence verification.** SPEC § 6.3 Phase 1 deviation continues — `filepath.Clean` resolves lexically.
- **Restoring `-h, --human` shorthand.** Phase 1–3 carry-forward continues; user demand has not surfaced.
- **Per-worker `sync.Pool` for buffers.** Each worker's buffers live on its goroutine stack frame for the lifetime of the worker; no cross-worker pooling. A `sync.Pool` would only help if workers shared a buffer pool across roots, which they don't (each `WalkRoot` spawns fresh workers).
- **`prctl(PR_SET_IO_FLUSHER)` / IO priority hints.** Out of scope for the throughput-focused milestone; these affect latency, not throughput.
- **Replacing `getdents` with `readdir`(3) or `getdents` (the older 32-bit variant).** `getdents64` is the only modern Linux interface; older variants are unsupported.
- **`O_PATH` / fanotify-based walking.** These are observability mechanisms, not enumeration; not relevant here.
- **macOS-specific syscall walker** (`getattrlist`, `getdirentriesattr`). SPEC § 1 / § 2 treats macOS as best-effort via stdlib; no fast path planned.
- **Windows fast path.** Same as macOS — stdlib only.

This file stays in-tree permanently as a historical record of the Phase 4 plan.

---

## 2. Repo bootstrap

`/home/sean/aix/dude` is on `master` with Phase 3's final commit (`cd7ac7a` "Phase 3 M6 fixup: codex review fixes"). Phase 4 work may happen on `master` (small commits) or on a feature branch — operator's call.

Verify before starting:
```sh
cd /home/sean/aix/dude
git status                  # clean working tree
git log --oneline -3        # expect: cd7ac7a, 3d6a34e (Phase 3 M6 + fixup), 82d91b2 (M5 fixup)
go build ./...              # green
make build fmt-check tidy-check vet test race lint   # green
./dude --version            # works
./dude /tmp                 # produces real output
./dude --tree --depth=2 /tmp                  # Phase 3 sanity
./dude --histo=all --json /tmp | jq '.histograms | keys'  # ["size","ext","tree"]
```

Each milestone (§ 5) should be one commit; `make build fmt-check tidy-check vet test race lint` must pass at every milestone boundary.

**New dependency:** `golang.org/x/sys` (BSD-3-Clause, listed in SPEC § 14). Added at the top of M2 (`go get golang.org/x/sys@latest`); `go mod tidy` after. The license-SHA256 file (`LICENSE.sha256`) does not need to track this — it covers the repo's own LICENSE.

The Phase 2/3 dep set (`cobra`, `doublestar/v4`, `progressbar/v3`, `goleak`) is unchanged.

---

## 3. Directory layout (additions / changes)

```
.
├── PHASE_4.md                       ← this file (new)
├── CHANGELOG.md                     ← updated in M6
├── bench/
│   └── walker_bench_test.go         ← new (build-tagged //go:build linux && benchwalk)
└── internal/
    ├── walk/
    │   ├── doc.go                   ← extended (mentions linux + coord)
    │   ├── walker.go                ← unchanged
    │   ├── coord/                   ← NEW PACKAGE (M1)
    │   │   ├── doc.go               ← new — package overview
    │   │   ├── coord.go             ← new — moved from stdlib/coordinator.go
    │   │   └── coord_test.go        ← new — moved from stdlib/coordinator_test.go
    │   ├── stdlib/
    │   │   ├── coordinator.go       ← REMOVED in M1 (moved to coord/)
    │   │   ├── coordinator_test.go  ← REMOVED in M1 (moved to coord/)
    │   │   ├── walker.go            ← updated — imports coord
    │   │   ├── walker_test.go       ← updated — switches to coord helpers
    │   │   └── (other files unchanged)
    │   └── linux/                   ← NEW PACKAGE (M2–M3, //go:build linux)
    │       ├── doc.go               ← new — package overview + build-tag
    │       ├── walker.go            ← new — Walker struct, NewWalker, WalkRoot, processJob
    │       ├── getdents.go          ← new — raw dirent64 parser + reusable buffer
    │       ├── getdents_test.go     ← new — dirent edge cases
    │       ├── statx.go             ← new — statx wrapper with minimal field mask
    │       ├── statx_test.go        ← new — statx wiring
    │       └── walker_test.go       ← new — unit-level + small-tree conformance
    └── cmd/dude/
        ├── walker_linux.go          ← new — //go:build linux — newLinuxWalker constructor
        ├── walker_other.go          ← new — //go:build !linux — sentinel-error constructor
        ├── main.go                  ← updated — --walker flag, dispatch
        ├── main_test.go             ← extended — flag parse + validation tests
        └── e2e_test.go              ← extended — cross-walker conformance + matrix
```

No new top-level packages outside `internal/walk/{coord,linux}` and `bench/`. The existing `internal/errs/`, `internal/walk/doc.go`, and other Phase 0 stubs remain unchanged.

---

## 4. File-by-file

This section gives the **intent and contract** for each Phase 4 file change. The full implementation derives from SPEC.md.

### 4.1 `internal/walk/coord/coord.go` (M1 — extracted from stdlib)

New file. Verbatim move of `internal/walk/stdlib/coordinator.go` with three changes:

1. Package declaration: `package coord` (was `package stdlib`).
2. Exported names:
   - `coordinator` → `Coordinator`
   - `newCoordinator` → `New`
   - `inFlight` → `InFlight`
   - `isCancelled` → `IsCancelled`
   - `isClosed` → `IsClosed`
   - `snapshot` → `Snapshot`
   - All other methods (`AddInFlight`, `Push`, `Pop`, `Done`, `SetRootError`, `RootError`) were already exported and keep their names.
3. Import path adjustments: only `context` / `sync` / `internal/model` — same as before.

```go
// Package coord owns the per-WalkRoot coordinator that schedules DirJob
// values across the worker pool. It is the shared substrate for both the
// portable stdlib walker (internal/walk/stdlib) and the Linux fast-path
// walker (internal/walk/linux). SPEC § 6.2 owns the contract.
//
// AIDEV-NOTE: Phase 4 extracted this from internal/walk/stdlib so both
// walker implementations share one tested coordinator. The behavior is
// byte-identical to the Phase 3 stdlib implementation — same lock
// discipline, same in-flight invariant, same cancellation semantics. The
// only changes were exports (Coordinator instead of coordinator,
// New instead of newCoordinator, etc.) for cross-package use.
package coord
```

`internal/walk/coord/coord_test.go` is a verbatim move of `coordinator_test.go` with the same export-name rewrites (`coordinator` → `Coordinator`, `newCoordinator` → `New`, etc.). All existing test assertions continue to hold — the coordinator's behavior did not change.

The internal-test-only methods (`InFlight`, `IsCancelled`, `IsClosed`, `Snapshot`) are exported only for the moved test file's use; the linux walker doesn't call them in production code. They remain "test helpers" by convention.

`AIDEV-NOTE:` on the export decision — Go's `internal/` rule already restricts callers to the `dude` module, so exporting these is not a public-API expansion; it's just inter-package access within `internal/walk/`. The alternative (a parallel unexported coordinator in each walker package) would be ~160 lines duplicated per walker × 2 walkers, and codex-review history shows duplication of synchronization primitives is the highest-risk class of duplication (different `sync.Cond` semantics in two places is exactly the kind of bug that's invisible until a race shows up under load).

### 4.2 `internal/walk/stdlib/walker.go` (M1 — minor edit for coord migration)

The only edit:

```go
// Before:
import (
    // ...
    // (none — coordinator was in-package)
)
// ...
coord := newCoordinator(walkCtx, workers)
// ...
coord.AddInFlight(1)

// After:
import (
    // ...
    "github.com/jafo/dude/internal/walk/coord"
)
// ...
coord := coord.New(walkCtx, workers)
// ...
coord.AddInFlight(1)
```

The local variable shadows the package name — acceptable in Go and consistent with stdlib's existing style (e.g. `time` is shadowed by `time` variables in some Phase 1 tests). If the shadow becomes unreadable, rename the variable to `coordinator` at this site only.

Helper-call sites (`coord.SetRootError`, `coord.RootError`, `coord.Pop`, `coord.Push`, `coord.Done`, `coord.AddInFlight`) are unchanged — they're already method calls on the value, not package-level functions.

`internal/walk/stdlib/walker_test.go`: replace test-helper calls (`coord.inFlight()` → `coord.InFlight()`, etc.) — purely mechanical.

**Validation: stdlib byte-identity.** After the M1 commit, run the full Phase 3 13-combo bit-identity matrix under stdlib (the only walker available pre-M2): output must be byte-identical to the matrix's pre-M1 baseline. This is a regression gate — Phase 4 must not regress stdlib.

### 4.3 `internal/walk/linux/getdents.go` (M2)

New file. Raw `linux_dirent64` parser.

```go
//go:build linux

package linux

import (
    "encoding/binary"
    "errors"
    "io"

    "golang.org/x/sys/unix"
)

// getdentsBufSize is the per-worker dirent buffer size in bytes. 64 KiB
// balances syscall overhead (larger buffers → fewer getdents calls per
// dir) against working-set pressure (smaller buffers → better cache
// residency). At ~280 bytes per dirent (worst case: 255-char d_name +
// the 19-byte fixed prefix, rounded to 8-byte d_reclen alignment), 64 KiB
// holds ~230 dirents — well above the 4096-entry batch flush. Most
// directories have fanout < 1000 and fit in a single getdents call.
//
// AIDEV-NOTE: This is allocation-once-per-worker; sized as an array so
// it lives on the goroutine stack frame (Go stacks grow on demand, so
// 64 KiB is fine). A heap slice + sync.Pool was considered and rejected
// — workers are short-lived (per-WalkRoot) and pool overhead dwarfs the
// allocation saving.
const getdentsBufSize = 64 << 10

// AIDEV-NOTE: The 64 KiB buffer is a local variable in workerLoop —
// allocated once per worker (workers live for one WalkRoot call). Go's
// escape analysis decides whether it ends up on the stack or heap; the
// contract here is "once-per-worker," not "on the stack." If escape
// analysis pushes it to the heap, we still get the once-per-worker
// reuse, which is what matters for throughput.

// linux_dirent64 layout (man 2 getdents64):
//   ino_t          d_ino;     // 8 bytes
//   off_t          d_off;     // 8 bytes
//   unsigned short d_reclen;  // 2 bytes — size of THIS record incl. d_name
//   unsigned char  d_type;    // 1 byte
//   char           d_name[];  // null-terminated; padded to 8-byte d_reclen alignment
//
// d_type values (man 5 dirent):
//   DT_UNKNOWN=0  DT_FIFO=1  DT_CHR=2  DT_DIR=4
//   DT_BLK=6      DT_REG=8   DT_LNK=10 DT_SOCK=12 DT_WHT=14
const (
    direntPrefixSize = 19 // 8+8+2+1
)

// dirent is the parsed view of one record from getdents64's buffer.
// Names point INTO the caller's buffer (no copy); callers that need a
// stable string must allocate (`string(dirent.Name)`). The walker does
// this exactly once per accounted entry, at Entry construction time.
type dirent struct {
    Ino   uint64
    Type  uint8
    Name  []byte // null-stripped, points into getdents buffer
}

// parseDirents walks the buffer filled by unix.Getdents and yields one
// dirent at a time. `n` is the count returned by Getdents (bytes
// consumed). `yield` returns false to stop early (cancellation).
//
// Returns the number of records yielded, or an error if a malformed
// record is encountered (d_reclen == 0, d_reclen < direntPrefixSize,
// d_reclen % 8 != 0, or d_reclen would extend past `n`).
//
// Endianness: getdents64 writes native-endian scalars (the syscall is
// kernel-internal struct copy — no on-wire conversion). Use
// binary.NativeEndian (Go 1.21+) so the parser works on ppc64 / s390x
// alongside the more common amd64 / arm64.
func parseDirents(buf []byte, n int, yield func(d dirent) bool) (int, error) {
    if n <= 0 {
        return 0, nil
    }
    if n > len(buf) {
        return 0, errors.New("getdents returned more bytes than buffer holds")
    }
    var count int
    offset := 0
    for offset < n {
        if n-offset < direntPrefixSize {
            return count, errors.New("dirent truncated: not enough bytes for fixed prefix")
        }
        // d_reclen is at offset 16 (after d_ino[0..8) and d_off[8..16)).
        reclen := binary.NativeEndian.Uint16(buf[offset+16 : offset+18])
        if reclen == 0 {
            return count, errors.New("dirent has zero d_reclen (would loop forever)")
        }
        if int(reclen) < direntPrefixSize {
            return count, errors.New("dirent d_reclen smaller than fixed prefix")
        }
        if reclen%8 != 0 {
            // linux_dirent64 is padded to 8-byte alignment by the kernel
            // (see fs/readdir.c filldir64). A reclen that isn't a multiple
            // of 8 means the buffer is corrupt.
            return count, errors.New("dirent d_reclen not 8-byte aligned")
        }
        if offset+int(reclen) > n {
            return count, errors.New("dirent d_reclen would extend past buffer")
        }
        ino := binary.NativeEndian.Uint64(buf[offset : offset+8])
        dtype := buf[offset+18]
        // d_name starts at offset 19 (within the record). It is null-
        // terminated and padded to make d_reclen a multiple of 8. We
        // trim at the first null.
        nameStart := offset + 19
        nameEnd := offset + int(reclen)
        if nameEnd > n {
            return count, errors.New("dirent name extends past buffer")
        }
        nameBytes := buf[nameStart:nameEnd]
        // Trim trailing nulls (padding) and the terminator. The kernel
        // guarantees at least one null byte; we look for the first.
        terminator := -1
        for i, b := range nameBytes {
            if b == 0 {
                terminator = i
                break
            }
        }
        if terminator < 0 {
            return count, errors.New("dirent d_name has no null terminator")
        }
        nameBytes = nameBytes[:terminator]
        // Skip "." and ".." — they're emitted by the kernel and must
        // never reach the walker. This is the only filtering we do in
        // the parser.
        if isDotOrDotDot(nameBytes) {
            offset += int(reclen)
            continue
        }
        d := dirent{Ino: ino, Type: dtype, Name: nameBytes}
        if !yield(d) {
            return count, io.EOF // caller-requested stop; not an error
        }
        count++
        offset += int(reclen)
    }
    return count, nil
}

func isDotOrDotDot(name []byte) bool {
    switch len(name) {
    case 1:
        return name[0] == '.'
    case 2:
        return name[0] == '.' && name[1] == '.'
    default:
        return false
    }
}

// readDirents wraps unix.Getdents with EINTR retry. On EOF (Getdents
// returns 0), returns (0, io.EOF). Other errors propagate unchanged.
func readDirents(fd int, buf []byte) (int, error) {
    for {
        n, err := unix.Getdents(fd, buf)
        if err == nil && n == 0 {
            return 0, io.EOF
        }
        if errors.Is(err, unix.EINTR) {
            continue
        }
        return n, err
    }
}
```

Tests cover:
- Empty directory (`unix.Getdents` returns 0 → `parseDirents` yields nothing).
- Single-entry directory (one valid dirent → yields once).
- Multi-entry directory with mixed `d_type` (REG/DIR/LNK/FIFO/SOCK/CHR/BLK/UNKNOWN).
- `.` and `..` are filtered.
- Truncated buffer (`d_reclen` extends past `n`) → returns error after the records it managed to read.
- Zero `d_reclen` → returns error (would loop forever).
- `d_reclen < 19` → returns error.
- `d_reclen % 8 != 0` → returns error (kernel pads to 8-byte alignment; misaligned record means buffer corruption).
- Native-endian parse round-trip: synthesize a `linux_dirent64`-shape record on the test host (so the parser sees the host's native bytes), feed it through `parseDirents`, assert recovered fields match. Catches accidental `binary.LittleEndian` regression on ppc64 / s390x.
- Names with embedded null padding (the kernel pads to 8-byte alignment; trailing nulls must be stripped).
- 255-character names (POSIX `NAME_MAX`).
- Early-stop via `yield(d) == false` → returns `io.EOF` and the count so far.
- EINTR retry loop in `readDirents`.

`AIDEV-NOTE:` on `parseDirents` taking a `yield` callback rather than returning a slice — yielding directly into the worker's processing loop means the worker can read one dirent, call `statx`, decide whether to flush, all without ever building an intermediate `[]dirent` slice. This is the per-entry allocation win that justifies the Phase 4 detour into raw parsing.

`AIDEV-NOTE:` on `Name` pointing into the caller's buffer — callers must NOT retain the `dirent.Name` slice across the next `Getdents` call (which will overwrite the buffer). The walker copies to a string via `string(d.Name)` exactly once per accounted entry. The parser explicitly documents the lifetime contract in the type comment.

`AIDEV-NOTE:` on filtering `.` / `..` in the parser, not in the worker — they're an artifact of the syscall interface; every walker on the planet filters them. Doing it in the parser keeps the worker's hot loop linear ("for each yielded dirent, statx then accumulate").

### 4.4 `internal/walk/linux/statx.go` (M2)

New file. Statx wrapper with minimal field mask.

```go
//go:build linux

package linux

import (
    "errors"
    "io/fs"
    "syscall"
    "time"

    "golang.org/x/sys/unix"

    "github.com/jafo/dude/internal/model"
)

// statxMask is the field union the reducer actually consumes (SPEC § 3.1
// table; PHASE_4.md § 4.4). It equals STATX_BASIC_STATS | STATX_BLOCKS
// minus times/ownership we don't read:
//
//   STATX_TYPE   — file type bits in stx_mode (regular/dir/lnk/fifo/sock/chr/blk)
//   STATX_MODE   — full mode bits (used by classifyKind via the Mode field)
//   STATX_NLINK  — st_nlink (informational; not used to gate dedup per SPEC § 3.2)
//   STATX_INO    — st_ino (dedup key)
//   STATX_SIZE   — st_size (apparent-mode bytes)
//   STATX_BLOCKS — st_blocks (disk-mode bytes)
//
// stx_dev_{major,minor} are always populated regardless of mask (kernel
// behavior; the mask is for "optional" fields). We use stx_dev_major /
// stx_dev_minor as the (dev) component of the dedup key via unix.Mkdev.
const statxMask uint32 = unix.STATX_TYPE | unix.STATX_MODE | unix.STATX_NLINK | unix.STATX_INO | unix.STATX_SIZE | unix.STATX_BLOCKS

// statxFlagsNoFollow / statxFlagsFollow are the per-call flag arguments
// for unix.Statx. AT_STATX_SYNC_AS_STAT matches stat(2) sync semantics
// (the default, but we set it explicitly to be insensitive to kernel
// default changes).
const (
    statxFlagsNoFollow = unix.AT_STATX_SYNC_AS_STAT | unix.AT_SYMLINK_NOFOLLOW
    statxFlagsFollow   = unix.AT_STATX_SYNC_AS_STAT
)

// errStatxIncomplete is returned by statAt when the kernel ignored part
// of our requested field mask (e.g. unusual filesystem; statx(2) says
// the kernel may clear bits in stx_mask even on success). Callers map
// this to runningErrs.Other and skip the entry — better than silently
// trusting zero-valued fields for accounting.
var errStatxIncomplete = errors.New("statx returned without all required fields")

// requiredStatxFields is the subset of statxMask the rest of the walker
// unconditionally reads (Mode + Ino + Size + Blocks). NLINK is requested
// for completeness with stdlib's Stat_t.Nlink, but the reducer never
// gates dedup on it (SPEC § 3.2 "We track every accounted leaf inode,
// not just nlink > 1"), so a missing NLINK bit downgrades to zero
// rather than rejecting the entry. TYPE is part of Mode in practice
// (S_IFMT bits live in stx_mode).
const requiredStatxFields = unix.STATX_TYPE | unix.STATX_MODE | unix.STATX_INO | unix.STATX_SIZE | unix.STATX_BLOCKS

// statAt invokes unix.Statx at `dirfd` for `name` (relative to dirfd) and
// fills the provided unix.Statx_t. The buffer is caller-owned (reusable)
// so we don't allocate per call.
//
// Returns the same errors unix.Statx returns; the caller maps EACCES /
// EPERM / ENOENT / etc. via the existing classifyMetadataErr logic.
// Additionally returns errStatxIncomplete when the kernel cleared any of
// the bits we depend on (see requiredStatxFields).
func statAt(dirfd int, name string, follow bool, out *unix.Statx_t) error {
    flags := statxFlagsNoFollow
    if follow {
        flags = statxFlagsFollow
    }
    if err := unix.Statx(dirfd, name, flags, int(statxMask), out); err != nil {
        return err
    }
    if out.Mask&requiredStatxFields != requiredStatxFields {
        return errStatxIncomplete
    }
    return nil
}

// statxToFileInfo wraps a unix.Statx_t in a minimal fs.FileInfo so we
// can pass it into the existing classifyKind / entryBytes helpers
// without duplicating the kind / bytes logic per walker. Only the
// methods classifyKind / entryBytes actually call are implemented; the
// rest panic to catch contract drift.
//
// AIDEV-NOTE: The stdlib walker calls into classifyKind / entryBytes
// helpers that take fs.FileInfo. Rather than duplicate that logic in
// the linux walker, we adapt unix.Statx_t to fs.FileInfo at the call
// site. This is a small adapter (~40 lines) and keeps the kind /
// accounting logic single-sourced. Helper extraction was considered;
// rejected because the fs.FileInfo interface is what the rest of the
// codebase already accepts.
type statxFileInfo struct {
    sx *unix.Statx_t
}

func (s statxFileInfo) Name() string       { return "" /* not used by callers */ }
func (s statxFileInfo) Size() int64        { return int64(s.sx.Size) }
func (s statxFileInfo) Mode() fs.FileMode  { return statxMode(s.sx) }
func (s statxFileInfo) ModTime() time.Time { panic("not used") } // statxMask doesn't request times
func (s statxFileInfo) IsDir() bool        { return s.sx.Mode&syscall.S_IFMT == syscall.S_IFDIR }
func (s statxFileInfo) Sys() any           { return statxSys{Sx: s.sx} }

// statxSys is the value returned by FileInfo.Sys() for callers expecting
// stat-like fields. The stdlib walker's statInfo helper unpacks
// *syscall.Stat_t; ours unpacks statxSys. We keep them in lockstep via
// the model.Entry contract (Dev/Ino/Nlink/Blocks/Size) — anything Phase
// 1+2+3 expects from statInfo is present here.
//
// Returning Sx so adapter callers can read kernel field names directly;
// statInfo (§ 4.5) is the wrapping function that does the right thing
// per platform.
type statxSys struct {
    Sx *unix.Statx_t
}

// statxMode reconstructs fs.FileMode from statx's stx_mode (POSIX type bits
// in the high nibble). Logic mirrors os/stat_linux.go's fillFromStat —
// we keep this in lockstep so classifyKind in the stdlib walker and ours
// return identical EntryKind values for the same inode.
func statxMode(sx *unix.Statx_t) fs.FileMode {
    var m fs.FileMode = fs.FileMode(sx.Mode) & 0o777
    switch sx.Mode & syscall.S_IFMT {
    case syscall.S_IFBLK:
        m |= fs.ModeDevice
    case syscall.S_IFCHR:
        m |= fs.ModeDevice | fs.ModeCharDevice
    case syscall.S_IFDIR:
        m |= fs.ModeDir
    case syscall.S_IFIFO:
        m |= fs.ModeNamedPipe
    case syscall.S_IFLNK:
        m |= fs.ModeSymlink
    case syscall.S_IFSOCK:
        m |= fs.ModeSocket
    case syscall.S_IFREG:
        // regular file — no mode bit beyond perms
    default:
        m |= fs.ModeIrregular
    }
    if sx.Mode&syscall.S_ISUID != 0 {
        m |= fs.ModeSetuid
    }
    if sx.Mode&syscall.S_ISGID != 0 {
        m |= fs.ModeSetgid
    }
    if sx.Mode&syscall.S_ISVTX != 0 {
        m |= fs.ModeSticky
    }
    return m
}

// statInfo (linux-walker-internal helper, sibling to stdlib's
// statInfo) extracts the same five values the rest of the walker
// machinery uses. Linux-walker callers pass unix.Statx_t directly; the
// stdlib walker passes fs.FileInfo via fi.Sys(). We do NOT export this
// to share with stdlib — the two implementations live in separate
// packages with separate interpretations of "what fi.Sys() looks like."
func statInfo(sx *unix.Statx_t) (dev, ino uint64, nlink uint32, blocks int64, ok bool) {
    return unix.Mkdev(sx.Dev_major, sx.Dev_minor),
        sx.Ino,
        sx.Nlink,
        int64(sx.Blocks),
        true
}
```

Tests cover:
- `statxMask` matches the documented field set (compile-time + runtime assert via `if statxMask != <expected> { t.Fatalf(…) }`).
- `statxMode` for each S_IFMT case (REG/DIR/LNK/FIFO/SOCK/CHR/BLK), plus mode-bit preservation (SUID/SGID/sticky) — paired against `os.Lstat` of a real fixture file with each kind.
- `statAt` on a real test directory: returns identical `dev`/`ino`/`nlink`/`size`/`blocks` to `unix.Lstat` (the latter is the syscall.Stat_t-flavored backing for `os.Lstat`).
- `statAt(follow=true)` on a symlink returns the target's stat; `statAt(follow=false)` returns the symlink's stat.
- `statAt` on a missing entry returns `unix.ENOENT` (wrapping; tests use `errors.Is`).
- `statAt` on a permission-denied entry returns `unix.EACCES` (created via `chmod 0` + restored in `t.Cleanup`).
- **`statAt` `stx_mask` validation**: a hand-constructed `unix.Statx_t` with `Mask` lacking one of `requiredStatxFields` produces `errStatxIncomplete` when fed through a test seam (since the kernel won't reliably drop bits on a regular ext4 testbed). The walker-level test (`walker_test.go`) confirms `errStatxIncomplete` rolls up to `Other++` via `classifyMetadataErr`'s default branch, mirroring the malformed-dirent path.

`AIDEV-NOTE:` on `statxMask` being **smaller** than `STATX_BASIC_STATS|STATX_BLOCKS` — the kernel allows masking out fields we don't read (times, uid, gid), which is a small per-call saving. The mask is the union of every field the rest of the codebase reads from `statInfo`'s return tuple; if a future change adds e.g. `mtime` to `model.Entry`, this mask MUST grow to match.

`AIDEV-NOTE:` on the `statxFileInfo` adapter — it implements only the `fs.FileInfo` methods that `classifyKind` and `entryBytes` actually call. The `ModTime()` panic catches future drift; if a caller starts reading times, the panic surfaces the missing mask bit.

### 4.5 `internal/walk/linux/walker.go` (M2)

New file. Walker struct, `NewWalker`, `WalkRoot`, `processJob`. Structure mirrors `stdlib/walker.go` exactly — the only differences are *how* dirents are read (raw `unix.Getdents` via `getdents.go`) and *how* stat is fetched (`unix.Statx` via `statx.go`).

```go
//go:build linux

package linux

import (
    "context"
    "errors"
    "fmt"
    "io"
    "io/fs"
    "path/filepath"
    "runtime"
    "sync"
    "syscall"

    "golang.org/x/sys/unix"

    "github.com/jafo/dude/internal/model"
    "github.com/jafo/dude/internal/walk/coord"
)

// readDirBatchSize matches stdlib's: SPEC § 6.2 step 4 mandates a 4096-
// entry flush boundary regardless of the walker implementation.
const readDirBatchSize = 4096

// Walker is the Phase 4 Linux fast-path filesystem walker built on
// unix.Getdents (raw dirent64 parsing) and unix.Statx (minimal field
// mask). Per-WalkRoot it spins up a coord.Coordinator + N workers and
// processes directories per SPEC § 6.2.
//
// AIDEV-NOTE: The control flow (open → stream → flush at 4096 → final
// batch → push subdirs; error classification at step 1/3/5; cancellation
// via select on walkCtx) is byte-for-byte the same as stdlib.Walker.
// Per-entry mechanics (Getdents vs ReadDir, Statx vs Lstat) are the
// only divergence — and they live in getdents.go / statx.go behind
// narrow function boundaries so the conformance contract is easy to
// verify (SPEC § 11.3 / § 6 DoD).
//
// The zero value is not ready; use NewWalker.
type Walker struct {
    perm      func(path string)
    verbose   func(path string, err error)
    brokenSym func(path string)
    cycleLog  func(path string)
}

// NewWalker returns a Walker that uses unix.Getdents + unix.Statx.
func NewWalker() *Walker {
    return &Walker{}
}

// SetPermReporter, SetVerboseLogger, SetBrokenSymlinkReporter,
// SetCycleReporter mirror stdlib.Walker exactly (PHASE_2.md § 4.2.3).
// CLI wiring in cmd/dude/walker_linux.go calls them in the same order
// as it does for stdlib.
func (w *Walker) SetPermReporter(perm func(path string))                   { w.perm = perm }
func (w *Walker) SetVerboseLogger(verbose func(path string, err error))    { w.verbose = verbose }
func (w *Walker) SetBrokenSymlinkReporter(broken func(path string))        { w.brokenSym = broken }
func (w *Walker) SetCycleReporter(cycle func(path string))                 { w.cycleLog = cycle }

// WalkRoot drains a single root operand into the sink. SPEC § 6.2 / § 6.3.
func (w *Walker) WalkRoot(ctx context.Context, opts model.WalkOptions, root model.RootSpec, sink chan<- model.ReducerInput) error {
    walkCtx, walkCancel := context.WithCancel(ctx)
    defer walkCancel()

    workers := opts.Workers
    if workers <= 0 {
        workers = runtime.NumCPU()
    }

    c := coord.New(walkCtx, workers)
    c.AddInFlight(1)
    c.Push(model.DirJob{
        Path:      root.Path,
        Dev:       root.Dev,
        Ino:       root.Ino,
        Blocks:    root.Blocks,
        Size:      root.Size,
        Depth:     0,
        RootIdx:   root.Idx,
        Ancestors: nil,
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

// workerLoop allocates its per-worker reusable buffers ONCE (here, on
// goroutine entry) and reuses them across every directory the worker
// processes. Go's escape analysis decides stack-vs-heap; we contract
// only that the allocation happens once per worker, not once per
// directory. No sync.Pool, no shared state across workers.
//
// AIDEV-NOTE: getdentsBuf and statxBuf MUST be per-worker, not per-job.
// Per-job allocation would defeat the whole Phase 4 win — the perf
// goal is a small constant number of allocations per WalkRoot call,
// not per entry. The benchmark in § 4.10 compares per-entry allocs/op
// against the stdlib walker (lower = better; absolute zero is not
// claimed because each WalkRoot call still allocates the worker pool
// and the result channel).
func (w *Walker) workerLoop(walkCtx context.Context, opts model.WalkOptions, c *coord.Coordinator, sink chan<- model.ReducerInput, rootDev uint64) {
    var (
        getdentsBuf [getdentsBufSize]byte
        statxBuf    unix.Statx_t
    )
    for {
        job, ok := c.Pop()
        if !ok {
            return
        }
        w.processJob(walkCtx, opts, c, sink, job, rootDev, getdentsBuf[:], &statxBuf)
        c.Done()
    }
}

// processJob runs the per-job pipeline (SPEC § 6.2 steps 1-6). The
// signature differs from stdlib's only in carrying the per-worker
// reusable buffers; the steps are identical.
func (w *Walker) processJob(walkCtx context.Context, opts model.WalkOptions, c *coord.Coordinator, sink chan<- model.ReducerInput, job model.DirJob, rootDev uint64, getdentsBuf []byte, statxBuf *unix.Statx_t) {
    isRoot := job.Depth == 0

    // Step 1: open the directory. unix.Open with O_RDONLY|O_DIRECTORY|O_CLOEXEC.
    // We deliberately do NOT pass O_NOFOLLOW: under -L the walker enqueues
    // DirJobs whose Path remains the *symlink* path (the entry-level resolver
    // confirms the target is a directory; the actual open follows the link).
    // Phase 2's symlink-to-directory root case (SPEC § 6.3 step 2 trailing-/
    // rule) likewise relies on the open following the link. The cycle check
    // upstream (entry-level resolver + Ancestors stack) already prevents
    // re-traversal of self-loops; O_NOFOLLOW at this site would gratuitously
    // break those legitimate cases.
    dirfd, err := unix.Open(job.Path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
    if err != nil {
        w.handleOpenErr(walkCtx, c, sink, opts, job, isRoot, err)
        return
    }
    defer func() { _ = unix.Close(dirfd) }()

    var (
        working     []model.Entry
        pending     []model.DirJob
        runningErrs model.ErrCounts
        readErr     error
    )

    // Stream entries in chunks via repeated Getdents calls.
streamLoop:
    for {
        n, gerr := readDirents(dirfd, getdentsBuf)
        if n > 0 {
            _, perr := parseDirents(getdentsBuf, n, func(d dirent) bool {
                if walkCtx.Err() != nil {
                    return false // cancellation: stop parsing
                }
                stop := w.processDirent(walkCtx, opts, sink, job, rootDev, dirfd, statxBuf, d, &working, &pending, &runningErrs)
                return !stop
            })
            if perr != nil && !errors.Is(perr, io.EOF) {
                // Malformed dirent — surface as a walk error on this
                // dir and abandon further enumeration. handleReaddirErr
                // (called via readErr below) classifies and increments
                // runningErrs.Other exactly once, then emits the final
                // batch with whatever entries we managed to process.
                // We deliberately do NOT bump runningErrs.Other or
                // call w.verbose here — that would double-count.
                readErr = perr
                break streamLoop
            }
        }
        if gerr != nil {
            if errors.Is(gerr, io.EOF) {
                break streamLoop // step 5a success
            }
            readErr = gerr
            break streamLoop // step 5b/5c handled below
        }
        if walkCtx.Err() != nil {
            return // cancelled mid-loop
        }
    }

    if readErr != nil && !errors.Is(readErr, io.EOF) {
        w.handleReaddirErr(walkCtx, c, sink, opts, job, isRoot, readErr, working, pending, runningErrs)
        return
    }

    // Step 5a: emit the final batch (success).
    finalBatch := model.DirBatch{
        DirPath:       job.Path,
        DirDev:        job.Dev,
        DirIno:        job.Ino,
        DirBytes:      dirBytes(job.Blocks, opts.ApparentSize),
        Depth:         job.Depth,
        RootIdx:       job.RootIdx,
        Entries:       working,
        SubdirCount:   len(pending),
        Continued:     false,
        Errs:          runningErrs,
        ErrUnreadable: false,
    }
    if !w.sendBatch(walkCtx, sink, finalBatch) {
        return
    }

    // Step 6: push pending subdirs.
    w.pushSubdirs(walkCtx, c, job, pending)
}

// processDirent runs the per-entry pipeline (SPEC § 6.2 step 3-4: statx
// → classify → -x/--exclude/-L → accumulate → flush at 4096).
// Returns true if the caller should stop the dirent loop (ctx cancelled
// during a flush).
func (w *Walker) processDirent(walkCtx context.Context, opts model.WalkOptions, sink chan<- model.ReducerInput, job model.DirJob, rootDev uint64, dirfd int, sxBuf *unix.Statx_t, d dirent, working *[]model.Entry, pending *[]model.DirJob, runningErrs *model.ErrCounts) bool {
    name := string(d.Name)
    childPath := filepath.Join(job.Path, name)

    // Step 3: statx the entry (no-follow by default; under -L the symlink
    // branch below does a second follow-call).
    if err := statAt(dirfd, name, false, sxBuf); err != nil {
        w.classifyMetadataErr(childPath, err, runningErrs)
        return false
    }
    fi := statxFileInfo{sx: sxBuf}
    kind := classifyKind(fi)

    // PHASE_2.md § 4.2.4 step 2: --one-file-system check.
    if opts.OneFS && kind == model.KindDir {
        entryDev, _, _, _, _ := statInfo(sxBuf)
        if entryDev != rootDev {
            return false
        }
    }

    // PHASE_2.md § 4.2.4 step 3: --exclude check.
    if opts.Excludes != nil {
        childRel := filepath.Join(job.RelPath, name)
        if opts.Excludes.Match(childRel, name) {
            return false
        }
    }

    // PHASE_2.md § 4.2.3 / § 4.2.4 step 4: -L target resolution.
    if opts.FollowSymlinks && kind == model.KindSymlink {
        // Second statx, this time following the symlink. ReUSES the same
        // sxBuf — the no-follow result is no longer needed.
        if err := statAt(dirfd, name, true, sxBuf); err != nil {
            switch {
            case isPermDenied(err):
                if w.perm != nil {
                    w.perm(childPath)
                }
                runningErrs.PermDenied++
            case isNotFound(err):
                emitBrokenSymlinkErr(w, childPath)
                runningErrs.Other++
            default:
                runningErrs.Other++
                if w.verbose != nil {
                    w.verbose(childPath, err)
                }
            }
            return false
        }
        fi = statxFileInfo{sx: sxBuf}
        kind = classifyKind(fi)
    }

    if kind == model.KindDir {
        dev, ino, _, rawBlocks, _ := statInfo(sxBuf)
        if opts.FollowSymlinks && opts.OneFS && dev != rootDev {
            return false
        }
        if opts.FollowSymlinks {
            if isCycle(job, dev, ino) {
                if w.cycleLog != nil {
                    w.cycleLog(childPath)
                }
                return false
            }
        }
        *pending = append(*pending, model.DirJob{
            Path:    childPath,
            RelPath: filepath.Join(job.RelPath, name),
            Dev:     dev,
            Ino:     ino,
            Blocks:  rawBlocks * 512,
            Size:    int64(sxBuf.Size),
            Depth:   job.Depth + 1,
            RootIdx: job.RootIdx,
        })
        return false
    }

    // Non-directory entry: accumulate.
    entry := buildEntry(name, fi, kind, opts.ApparentSize, sxBuf)
    *working = append(*working, entry)

    // Step 4: 4096-cap flush.
    if len(*working) >= readDirBatchSize {
        batch := model.DirBatch{
            DirPath:       job.Path,
            DirDev:        job.Dev,
            DirIno:        job.Ino,
            DirBytes:      dirBytes(job.Blocks, opts.ApparentSize),
            Depth:         job.Depth,
            RootIdx:       job.RootIdx,
            Entries:       *working,
            SubdirCount:   0,
            Continued:     true,
            Errs:          *runningErrs,
            ErrUnreadable: false,
        }
        if !w.sendBatch(walkCtx, sink, batch) {
            return true // cancelled
        }
        *working = nil
        *runningErrs = model.ErrCounts{}
    }
    return false
}

// handleOpenErr, handleReaddirErr, classifyMetadataErr, pushSubdirs,
// sendBatch, classifyKind, buildEntry, entryBytes, dirBytes,
// isPermDenied, isNotFound, emitBrokenSymlinkErr, isCycle are all
// identical in spirit to stdlib's. To avoid drift, we duplicate the
// bodies VERBATIM (modulo unix.* types in place of fs.FileInfo where
// they appear).
//
// AIDEV-NOTE: This is intentional duplication. The two walkers must
// behave identically (SPEC § 11.3 conformance contract); divergence is
// a bug. We chose duplication over extraction because:
//   1. Most of these helpers (handleOpenErr / handleReaddirErr /
//      classifyMetadataErr) take walker-specific arguments
//      (*coord.Coordinator + per-worker buffers); refactoring to a
//      shared package would require passing all that state.
//   2. The classifyKind / buildEntry / entryBytes / dirBytes group
//      operates on fs.FileInfo — stdlib uses os.Lstat's, linux uses
//      our statxFileInfo wrapper. The interface lines up; sharing the
//      function bodies would require either a third package
//      (internal/walk/wcommon) or accepting an interface-bag arg, both
//      of which add abstraction taxes for a small saving.
// The conformance tests catch drift if any helper diverges; M5's
// cross-walker JSON-equality matrix is the regression gate.

// Compile-time assertion that *Walker satisfies walk.Walker.
var _ interface {
    WalkRoot(context.Context, model.WalkOptions, model.RootSpec, chan<- model.ReducerInput) error
} = (*Walker)(nil)
```

**Per-entry pipeline divergences from stdlib:**

1. **Dirent source** — `unix.Getdents` (raw `int` fd + `[]byte` buffer) instead of `(*os.File).ReadDir` (allocates `[]os.DirEntry`).
2. **Per-entry stat** — `unix.Statx(dirfd, name, AT_STATX_SYNC_AS_STAT|AT_SYMLINK_NOFOLLOW, mask, &sxBuf)` instead of `os.Lstat(childPath)`. Both produce equivalent FileInfo data for the same inode; the linux path saves:
   - One `string(childPath)` build (`Lstat` takes a full path; `Statx` takes `(dirfd, name)`).
   - One `os.FileInfo` allocation (we use a stack-allocated `statxFileInfo` wrapper).
   - The Go runtime's full `Lstat` plumbing (which internally calls `LstatNoFollow` → `unix.Fstatat`).
   - The `Stat_t` fields we don't read (times, uid, gid).
3. **`-L` target stat** — Same `unix.Statx` call but with `flags = AT_STATX_SYNC_AS_STAT` (no `AT_SYMLINK_NOFOLLOW`). Same call, same reusable buffer — costs nothing extra.
4. **Cancellation check granularity** — Stdlib checks `walkCtx.Err()` only at sink-send boundaries; linux additionally checks inside `parseDirents`'s yield-callback so a giant directory (≫10⁵ entries) responds to cancel without finishing parsing first. The check is amortized — once per yielded dirent, ~3 ns vs the ~1 µs `Statx` call.

Helpers `handleOpenErr`, `handleReaddirErr`, `classifyMetadataErr`, `pushSubdirs`, `sendBatch`, `classifyKind`, `buildEntry`, `entryBytes`, `dirBytes`, `isPermDenied`, `isNotFound`, `emitBrokenSymlinkErr`, `isCycle` are **verbatim copies** of their stdlib counterparts (with `int` `dirfd` substituted where the stdlib version uses a handle and `*unix.Statx_t` where the stdlib version uses `fs.FileInfo`). See M5's conformance tests for the regression gate against drift.

`AIDEV-NOTE:` on **omitting** `O_NOFOLLOW` at the dir open — under `-L` the walker resolves a symlink-to-directory at the entry-level resolver (statx with follow) and enqueues a `DirJob` whose `Path` is the symlink path; when the worker pops that job and opens it, the open MUST follow the link to reach the real directory. The cycle-detection ancestor stack (`isCycle` on `(Dev, Ino)`) prevents re-traversal of self-loops, so we don't need `O_NOFOLLOW` as a second line of defense. The SPEC § 6.3 trailing-`/` symlink-to-directory root operand case also relies on follow-at-open.

`AIDEV-NOTE:` on `unix.O_DIRECTORY` — guarantees `open` returns `ENOTDIR` if the target is not a directory. Non-directory operands never reach this path (CLI pre-stat routes them as `RootEntry`, not `WalkRoot`); `O_DIRECTORY` is a defensive guard against future refactors that might allow a non-dir to reach the queue.

Tests (`internal/walk/linux/walker_test.go`) cover:
- Single-file directory: `WalkRoot` emits one DirBatch with one Entry.
- Multi-file directory: ordering of Entries is filesystem-order (kernel-returned dirent order); the reducer sorts post-Phase-C.
- Big directory (5000 files): two DirBatches, first `Continued: true` with 4096 Entries.
- Subdirectory: parent DirBatch's `SubdirCount == 1`; child DirJob enqueued.
- Unreadable subdir (`chmod 0`): parent emits its final batch normally; child job opens with EACCES → emits `ErrUnreadable: true` final batch with pre-stat'd self-bytes.
- Hardlinked file across two subdirs: walker emits two Entries with identical `Dev`/`Ino`; reducer's Phase B picks the owner.
- Symlink, no `-L`: `Entry{Kind: KindSymlink, Bytes: <symlink's own blocks>}`.
- Symlink, `-L`, to file: target-stat overwrites; `Entry{Kind: KindFile, Dev: target.dev, Ino: target.ino}`.
- Symlink, `-L`, to dir: `pending` gains a `DirJob` for the resolved dir; cycle detection runs.
- Broken symlink under `-L`: emits `brokenSym` callback + `Other++`; no Entry added.
- `-x` across mount points: cross-fs dir silently skipped.
- `--exclude`: glob filters entries; no Entry added for matched basenames.
- Cancellation: SIGINT mid-walk → workers exit, no batches arrive after `walkCtx.Done()`, no goroutine leak (`goleak`).
- Malformed dirent injection (via a test seam that overrides `readDirents` with a closure returning a hand-crafted buffer): `parseDirents` returns an error and the worker bumps `Other++`.

### 4.6 `cmd/dude/walker_linux.go` (M3)

New file. `//go:build linux`.

```go
//go:build linux

package main

import (
    "github.com/jafo/dude/internal/walk"
    "github.com/jafo/dude/internal/walk/linux"
)

// linuxWalkerAvailable reports whether this binary was built with the
// linux walker. On linux: true; on non-linux: false (see walker_other.go).
func linuxWalkerAvailable() bool { return true }

// newLinuxWalker constructs the Linux fast-path walker. The CLI's wiring
// (perm reporter, verbose logger, broken-symlink reporter, cycle
// reporter) is layered on by the caller, identical to stdlib's wiring.
func newLinuxWalker() walk.Walker {
    return linux.NewWalker()
}
```

### 4.7 `cmd/dude/walker_other.go` (M3)

New file. `//go:build !linux`.

```go
//go:build !linux

package main

import (
    "github.com/jafo/dude/internal/walk"
)

// linuxWalkerAvailable reports false on non-linux platforms.
func linuxWalkerAvailable() bool { return false }

// newLinuxWalker on non-linux returns nil. The CLI's validation in
// resolveWalker (§ 4.8) rejects --walker=linux at flag-parse time on
// non-linux, so this function is never called on the happy path. It
// exists only to make the constructor symbol present in every build
// (otherwise main.go's dispatch wouldn't compile on non-linux).
//
// Tests that bypass resolveWalker MUST check linuxWalkerAvailable()
// before calling — calling the returned nil walker will panic.
func newLinuxWalker() walk.Walker {
    return nil
}
```

`AIDEV-NOTE:` on the split — the `internal/walk/linux` package is build-tagged `//go:build linux`. Importing it from a non-linux build would fail (`build constraints exclude all Go files in <package>`). The `walker_linux.go` / `walker_other.go` pair walls the import behind the same constraint. SPEC § 11.3's "macOS build-only smoke" CI step is the regression gate (any accidental import would fail the macOS build).

`AIDEV-NOTE:` on `linuxWalkerAvailable()` being a function (not a const) — it could be a `const linuxWalkerAvailable = true/false` per file, but a function lets future caller code accept `(name string) (walk.Walker, error)` shape without const-vs-function divergence. Trivial overhead either way.

### 4.8 `cmd/dude/main.go` (M3 — `--walker` flag + dispatch)

**New flag:**

```go
rootCmd.Flags().StringVar(&rootOpts.walker, "walker", "auto", "Walker implementation: auto|linux|stdlib (default auto)")
```

**`runOpts` extension:**

```go
type runOpts struct {
    // ... existing Phase 1+2+3 fields ...
    walker string  // "auto" | "linux" | "stdlib"
}
```

**Validation (in `runDude`, after the existing flag-validation block):**

```go
resolvedWalker, err := resolveWalker(rootOpts.walker)
if err != nil {
    cw.Errf("%s", err.Error())
    return &exitCodeError{code: 1, err: err}
}

// resolvedWalker is now "linux" or "stdlib" (never "auto").

func resolveWalker(name string) (string, error) {
    switch name {
    case "auto":
        if runtime.GOOS == "linux" {
            return "linux", nil
        }
        return "stdlib", nil
    case "linux":
        if runtime.GOOS != "linux" {
            return "", fmt.Errorf("--walker=linux is only available on linux (this binary was built for %s)", runtime.GOOS)
        }
        return "linux", nil
    case "stdlib":
        return "stdlib", nil
    default:
        return "", fmt.Errorf("invalid --walker=%q (want: auto|linux|stdlib)", name)
    }
}
```

**Dispatch (replacing the existing `walker := stdlib.NewWalker()` line at main.go:307):**

```go
var walker walk.Walker
switch resolvedWalker {
case "linux":
    if !linuxWalkerAvailable() {
        // Unreachable on the happy path — resolveWalker rejects
        // --walker=linux on non-linux at flag-validation time. This
        // defensive check exists in case a future refactor lets the
        // dispatch be reached without validation (e.g. test harness).
        err := fmt.Errorf("--walker=linux is not built into this binary")
        cw.Errf("%s", err.Error())
        return &exitCodeError{code: 1, err: err}
    }
    walker = newLinuxWalker()
case "stdlib":
    walker = stdlib.NewWalker()
default:
    // Unreachable — resolveWalker validates above.
    err := fmt.Errorf("internal error: unresolved walker %q", resolvedWalker)
    cw.Errf("%s", err.Error())
    return &exitCodeError{code: 1, err: err}
}
walker.SetPermReporter(cw.ReportPerm)
walker.SetVerboseLogger(func(path string, err error) {
    cw.ReportVerbose("walk error: %s: %v", path, err)
})
walker.SetBrokenSymlinkReporter(func(path string) {
    cw.Errf("cannot access %s: No such file or directory", path)
})
walker.SetCycleReporter(func(path string) {
    cw.ReportVerbose("skip %s: directory cycle", path)
})
```

**Walker interface widening (one-line change to `internal/walk/walker.go`):**

```go
// Walker is the abstract filesystem walker contract. Each implementation
// (stdlib, linux) must support the same four callback setters so the CLI
// can wire them uniformly. PHASE_4.md § 4.6/4.7/4.8.
type Walker interface {
    WalkRoot(ctx context.Context, opts model.WalkOptions, root model.RootSpec, sink chan<- model.ReducerInput) error
    SetPermReporter(perm func(path string))
    SetVerboseLogger(verbose func(path string, err error))
    SetBrokenSymlinkReporter(broken func(path string))
    SetCycleReporter(cycle func(path string))
}
```

Stdlib's `*Walker` already implements all five methods (Phase 1+2). Linux's `*Walker` implements them per § 4.5. Both compile against the widened interface.

**JSON `meta` extension (optional Phase 4 polish):**

The render layer gains an optional top-level `meta` field reporting the resolved walker, useful for distinguishing `--walker=linux` from `--walker=stdlib` JSON outputs that should be byte-identical (per the conformance contract). **Off by default** — adding it would change every existing JSON byte-identity baseline. Phase 4 ships this as an in-test diagnostic only (the conformance test reads `meta.walker` when present), NOT in the user-facing JSON. Deferred to a future phase or operator request.

Tests (`cmd/dude/main_test.go`) cover:

| Test | Assertion |
| --- | --- |
| `TestWalkerFlagParses` | `--walker=linux` parses; opts.walker == "linux". `--walker=stdlib` parses; opts.walker == "stdlib". `--walker=auto` (default) parses; opts.walker == "auto". |
| `TestWalkerFlagInvalid` | `--walker=foo` returns parse error → exit 1; error message contains `"invalid --walker=\"foo\" (want: auto|linux|stdlib)"`. |
| `TestWalkerAutoResolves` | `resolveWalker("auto")` returns "linux" on linux, "stdlib" elsewhere. (Two subtests; second skipped on linux via `runtime.GOOS`.) |
| `TestWalkerLinuxOnNonLinux` | On non-linux (skipped on linux): `resolveWalker("linux")` returns error containing `"only available on linux"`. |
| `TestWalkerStdlibAlways` | `resolveWalker("stdlib")` returns "stdlib" regardless of GOOS. |
| `TestNewLinuxWalkerAvailability` | `linuxWalkerAvailable()` matches `runtime.GOOS == "linux"`. |

### 4.9 `cmd/dude/e2e_test.go` (M5 — cross-walker conformance + matrix)

**New tests:**

1. **`TestE2E_WalkerConformance`** — For each fixture in the existing `OracleFixtures()` list, run `dude --walker=stdlib --json` and `dude --walker=linux --json` against the fixture, strip volatile fields via `render.StripVolatile`, assert byte-identity. **Linux-only** (`testing.Short` skip on non-linux via `if runtime.GOOS != "linux" { t.Skip(…) }`). Subtests per fixture; uses the existing subprocess test harness (Phase 2's `runDude` helper).

2. **`TestE2E_WalkerConformanceCanonical`** — SPEC § 11.3's **canonical conformance form**: `dude --walker=stdlib --json --bytes --apparent-size --sort=name <fixture>` is byte-identical (post-`StripVolatile`) to `dude --walker=linux --json --bytes --apparent-size --sort=name <fixture>` for every fixture. This is the explicit SPEC-mandated case — the Phase 3 13-combo matrix happens not to include this specific quadruple of flags, so we name it as a separate test to guarantee coverage. Linux-only.

3. **`TestE2E_WalkerConformanceMatrix`** — For each fixture × each Phase 3 13-combo, run both walkers and assert stable-subset byte-identity. 16 fixtures × 13 combos = 208 conformance assertions. Linux-only. Parallel `t.Parallel()` per subtest to keep runtime under 60s.

4. **`TestE2E_WalkerConformanceTraversalFlags`** — Cross-walker JSON byte-identity (post-`StripVolatile`) for every Phase 2 traversal-semantic flag combination, against the Phase 2 fixture suite that exercises each: `-L` (NewSymlinkAsOperand, NewInTreeSymlinkNoFollow + `-L`, NewBrokenSymlinkInTree + `-L`), `-l` (NewHardlinkAcrossDirs + `-l`), `-x` (NewCrossFSDir + `-x`, NewCrossFSDir + `-L -x` to exercise the **resolved-target cross-device** case per SPEC § 3.6), `-l --shallow` (interactions). Each combo is one subtest; subtests are `t.Parallel()`. **Why named explicitly:** Phase 3's 13-combo matrix uses only Phase 1+3 flags; SPEC § 3.6 / § 6.2 step 3 promise that `-L`, `-l`, `-x` work identically across walkers, and the conformance contract is meaningless if those flags aren't covered.

5. **`TestE2E_WalkerLinuxCancellation`** — Spawn `dude --walker=linux --tree /home`, SIGINT mid-walk, verify exit 2 + `(interrupted)` footer + no goroutine leak (`goleak.VerifyNone(t)` in the subprocess's own test harness via `--goleak` env var, mirroring Phase 2's approach).

6. **`TestE2E_WalkerLinuxBitIdentityRerun`** — Run `dude --walker=linux --json --tree --depth=3 --histo=all --bytes /tmp` 10 times; assert all 10 stable-subset outputs are byte-identical. Same shape as the Phase 3 matrix's per-combo bit-identity check; this just locks in linux-specific determinism (the linux walker uses raw `getdents` ordering, which is filesystem-order — the reducer's lex-sort eliminates ordering as a determinism risk, but the explicit test gates that).

7. **`TestE2E_WalkerLinuxBuildTagPresence`** — A non-test assertion that fails the linux conformance suite if `linuxWalkerAvailable()` returns false; safety net for CI configuration bugs.

8. **`TestE2E_WalkerAutoDefault`** — `dude --json /tmp` (no explicit `--walker`) is byte-identical to `dude --walker=linux --json /tmp` on linux; same as `dude --walker=stdlib --json /tmp` on non-linux. Confirms the `auto` resolution.

9. **`TestE2E_WalkerInvalidExits1`** — `dude --walker=foo /tmp` exits 1; stderr contains the documented error.

`AIDEV-NOTE:` on `TestE2E_WalkerConformanceMatrix` being the regression gate for divergence — if any per-entry pipeline step (statx mask, dirent parsing, error classification) drifts between stdlib and linux, this test fails for at least one combo on at least one fixture. The 208-assertion matrix is the cheap insurance policy against "the two walkers slowly drift apart."

### 4.10 `bench/walker_bench_test.go` (M5 — benchmark harness)

New file. `//go:build linux && benchwalk` — opt-in via `go test -tags=benchwalk ./bench/...`.

```go
//go:build linux && benchwalk

package bench

import (
    "context"
    "fmt"
    "io"
    "os"
    "os/exec"
    "path/filepath"
    "strconv"
    "testing"
    "time"

    "github.com/jafo/dude/internal/model"
    "github.com/jafo/dude/internal/walk"
    "github.com/jafo/dude/internal/walk/linux"
    "github.com/jafo/dude/internal/walk/stdlib"
)

// envIntOr reads the named env var and parses it as int; falls back to def.
func envIntOr(name string, def int) int { /* … */ }

// benchTree generates (or reuses) a tree under $BENCH_TMP (default
// /tmp/dude-bench-tree) with NumFiles files in NumDirs dirs. The tree
// is reused across benchmark runs to amortize generation cost; pass
// BENCH_REGENERATE=1 to force regeneration. Total bytes ≈ NumFiles ×
// avgFileSize (default 4 KiB; override with BENCH_FILE_BYTES).
func benchTree(b *testing.B) string {
    nf := envIntOr("BENCH_FILES", 10000)
    nd := envIntOr("BENCH_DIRS", 500)
    avg := envIntOr("BENCH_FILE_BYTES", 4096)
    /* generate or skip; return root path */
}

// BenchmarkWalkerStdlib measures the stdlib walker's per-WalkRoot cost
// against the cached bench tree. b.ReportAllocs() surfaces the
// per-iteration allocation profile (note: each iteration allocates the
// worker pool, the sink channel, a drain goroutine, and per-entry
// strings — absolute "zero allocs" is not achievable; the value is in
// the cross-walker delta vs BenchmarkWalkerLinux).
func BenchmarkWalkerStdlib(b *testing.B) {
    root := benchTree(b)
    rs := buildRootSpec(b, root)
    w := stdlib.NewWalker()
    benchWalker(b, w, rs)
}

// BenchmarkWalkerLinux is the same but for the linux walker.
func BenchmarkWalkerLinux(b *testing.B) {
    root := benchTree(b)
    rs := buildRootSpec(b, root)
    w := linux.NewWalker()
    benchWalker(b, w, rs)
}

func benchWalker(b *testing.B, w walk.Walker, rs model.RootSpec) {
    b.ReportAllocs()
    b.ResetTimer()
    for i := 0; i < b.N; i++ {
        sink := make(chan model.ReducerInput, 1024)
        done := make(chan struct{})
        go func() {
            for range sink { /* drain */ }
            close(done)
        }()
        if err := w.WalkRoot(context.Background(), model.WalkOptions{Workers: 0}, rs, sink); err != nil {
            b.Fatalf("WalkRoot: %v", err)
        }
        close(sink)
        <-done
    }
}

// TestBenchmarkAgainstDU is an OPTIONAL informational test (not a bench)
// that records dude's wall-clock vs `du -sh` for the reference dataset
// and writes the numbers to bench/BENCHMARKS.md. Skipped under -short
// and on systems missing /usr/bin/du.
func TestBenchmarkAgainstDU(t *testing.T) {
    if testing.Short() {
        t.Skip("skipping bench in short mode")
    }
    /* time dude --walker={stdlib,linux,du-sh}; append to BENCHMARKS.md */
}
```

The benchmark file is **not** required for CI. It's an opt-in tool for the operator to:
1. Reproduce SPEC § 12's tracked-goal numbers on a dedicated bench host.
2. Catch perf regressions during refactors.
3. Build the data-point table in CHANGELOG when shipping a release.

`AIDEV-NOTE:` on the bench tree being reused — the generator (`benchTree`) is expensive (writing 10k files takes ~5 s on local SSD). Reuse is keyed on `$BENCH_TMP/_marker` containing the file/dir counts; `BENCH_REGENERATE=1` forces regen. Tests using a stale tree don't change correctness because the marker is matched; they just measure throughput on whatever the tree currently is.

### 4.11 `internal/walk/doc.go` (M2 — doc update)

```go
// Package walk hosts filesystem-walker implementations:
//   - stdlib (Phase 1, all OSes): os.ReadDir + os.Lstat
//   - linux  (Phase 4, //go:build linux): unix.Getdents + unix.Statx
//   - uring  (Phase 5, planned): batched statx via io_uring
//
// The Walker interface lives here; per-WalkRoot scheduling primitives
// live in walk/coord. SPEC.md § 6.2 and § 6.3.
package walk
```

### 4.12 `CHANGELOG.md` (M6)

Append a Phase 4 section. Mirror Phase 3's CHANGELOG voice:

```markdown
## Phase 4 — Linux fast path (released)

- `internal/walk/linux`: Linux-only walker built on `unix.Getdents`
  (raw `linux_dirent64` parsing into a reusable 64 KiB buffer) and
  `unix.Statx` with a minimal field mask (`STATX_TYPE | STATX_MODE |
  STATX_NLINK | STATX_INO | STATX_SIZE | STATX_BLOCKS`). Per-worker
  reusable buffers; no per-entry allocation beyond the unavoidable
  `string(d_name)` and `[]model.Entry` slice grow.
- Shared `internal/walk/coord` package extracted from
  `internal/walk/stdlib/coordinator.go`. Both walkers share one
  coordinator implementation; the migration is byte-identical at the
  binary level.
- `--walker=auto|linux|stdlib` CLI flag. `auto` selects `linux` on
  linux, `stdlib` elsewhere. `--walker=linux` on non-linux exits 1
  with a descriptive error.
- Cross-walker conformance: every fixture × every Phase 3 13-combo
  produces byte-identical stable-subset JSON under both walkers
  (208 cross-walker assertions per CI run, linux-only).
- Tracked performance goals (not gated; recorded informally in
  `bench/BENCHMARKS.md` when run on a dedicated host):
  - vs `du -sh` warm: ~3-5×
  - vs `du -sh` cold: ~1.5-2×
- New dependency: `golang.org/x/sys/unix` (BSD-3-Clause).
- All Phase 1+2+3 fixture round-trips still pass under both walkers.

## Phase 3 — Tree view & histograms (released)
... existing Phase 3 entries ...
```

---

## 5. Tasks (ordered into buildable milestones)

Each milestone is one commit; `make build fmt-check tidy-check vet test race lint` must pass at every milestone boundary.

### Milestone 1 — Extract `internal/walk/coord`

- Create `internal/walk/coord/{doc.go, coord.go, coord_test.go}`.
- Move `internal/walk/stdlib/coordinator.go` → `internal/walk/coord/coord.go` with the rename-export sweep (`coordinator` → `Coordinator`, `newCoordinator` → `New`, `inFlight` → `InFlight`, `isCancelled` → `IsCancelled`, `isClosed` → `IsClosed`, `snapshot` → `Snapshot`). Mechanically equivalent — no behavior changes.
- Move `internal/walk/stdlib/coordinator_test.go` → `internal/walk/coord/coord_test.go` with the same export-name sweep.
- Update `internal/walk/stdlib/walker.go` to import `internal/walk/coord` and use `coord.New(walkCtx, workers)` / `coord.*` types.
- Run the full Phase 3 13-combo bit-identity matrix under stdlib (still the only walker). Must be byte-identical to the pre-M1 matrix output. **This is the regression gate.**

Verify: `make test race`. Smoke: existing stdlib tests pass; coord tests pass; `./dude /tmp` unchanged.

### Milestone 2 — `internal/walk/linux` skeleton + getdents + statx

- `go get golang.org/x/sys@latest` (single dep add); `go mod tidy`. Add to `LICENSE.sha256` if license-tracking convention demands it (Phase 0 set the convention — re-check; probably not since x/sys is not vendored, just imported).
- Implement `internal/walk/linux/{doc.go, getdents.go, getdents_test.go}` per § 4.3.
- Implement `internal/walk/linux/{statx.go, statx_test.go}` per § 4.4.
- Implement `internal/walk/linux/{walker.go, walker_test.go}` per § 4.5. Use `coord.New` from M1. The walker compiles, satisfies the Walker interface, passes its own unit tests.
- Update `internal/walk/doc.go` per § 4.11.
- **The CLI does NOT yet route through the linux walker** — stdlib remains the only walker available to users. Linux walker is gated behind tests only at this milestone.

Verify: `make test race`. Smoke: `go test ./internal/walk/linux -race` passes; stdlib's tests still pass.

### Milestone 3 — `--walker` CLI flag + dispatch + Walker interface widening

- Widen `internal/walk/walker.go`'s `Walker` interface to include the four callback setters per § 4.8 (`SetPermReporter`, `SetVerboseLogger`, `SetBrokenSymlinkReporter`, `SetCycleReporter`).
- Implement `cmd/dude/walker_linux.go` (`//go:build linux`) per § 4.6.
- Implement `cmd/dude/walker_other.go` (`//go:build !linux`) per § 4.7.
- Add `--walker` flag + `resolveWalker` + dispatch in `cmd/dude/main.go` per § 4.8.
- Update `cmd/dude/main_test.go` per § 4.8 test table.
- Smoke: `./dude --walker=linux /tmp` works on linux; `./dude --walker=stdlib /tmp` works on both linux and non-linux; `./dude --walker=foo /tmp` exits 1.

Verify: `make test race`. Smoke: `./dude --walker=linux /tmp` produces output; `./dude --walker=auto --version` prints `dude 0.0.0-dev`.

### Milestone 4 — Linux walker error/edge coverage

Targeted unit tests filling out the corners that M2 didn't cover (because M2 focused on happy-path getdents + statx):

- Unreadable dir (`chmod 0`) — confirms `ErrUnreadable: true` final batch + `PermDenied++` + sentinel callback fires (one per unique path).
- ENOENT race (delete a file between Getdents and Statx) — confirms `NotFound++` + verbose-only log; no batch failure.
- `-L` broken symlink — confirms `brokenSym` callback fires unconditionally + `Other++` + no row for the broken target.
- `-L` cycle (`/r/loop -> .`) — confirms `cycleLog` callback fires + silent skip + no counter bump.
- `-L` cycle (transitive: `/a -> /b -> /a`) — confirms ancestor stack catches it on the second hop.
- `-x` across bind-mount — confirms cross-fs dir skipped silently.
- `-L -x` resolved-target cross-device — confirms the post-resolution re-check (linux/walker.go's `if opts.FollowSymlinks && opts.OneFS && dev != rootDev` branch) drops a symlink-to-dir whose **target** lives on a different filesystem. Mirrors `stdlib`'s existing test for the same case (SPEC § 3.6).
- `-x` cross-device non-directory retention — confirms a non-directory entry with `dev != rootDev` is STILL accounted (SPEC § 3.6: "Non-directory entries with a different `st_dev` (e.g. file bind-mounts) are still accounted").
- `--exclude '*.tmp'` — confirms basename glob matches; root-relative glob matches.
- Very long name (255 char `NAME_MAX`) — confirms `string(d.Name)` doesn't truncate.
- Symlink-to-special (`-L` to a FIFO) — confirms `Kind == KindSpecial`, `Bytes` per § 3.1.
- Malformed dirent injection (test seam): confirms `Other++` + verbose-only log on parse error.
- Hardlinked file across two subdirs: walker emits both Entries with identical `(Dev, Ino)`; reducer's existing dedup picks the owner. (The walker doesn't dedup; this test verifies it just emits the raw entries.)

Verify: `make test race`. Smoke: `go test ./internal/walk/linux -race -run 'TestEdge'`.

### Milestone 5 — Cross-walker conformance E2E + bit-identity matrix extension

- Extend `cmd/dude/e2e_test.go` with the tests per § 4.9.
- `TestE2E_WalkerConformance` (16 fixtures × 1 baseline combo = 16 assertions).
- `TestE2E_WalkerConformanceMatrix` (16 fixtures × 13 combos = 208 assertions).
- `TestE2E_WalkerLinuxCancellation` (1 assertion; goleak-clean).
- `TestE2E_WalkerLinuxBitIdentityRerun` (1 fixture × 1 combo × 10 reruns = 9 baseline comparisons).
- `TestE2E_WalkerAutoDefault` (2 assertions: default == linux on linux; default == stdlib on macOS).
- `TestE2E_WalkerInvalidExits1` (1 assertion).
- All marked `t.Parallel()` to keep runtime under 60 s on a 4-core CI runner.
- Create `bench/walker_bench_test.go` per § 4.10 (build-tagged; not run by CI).

Verify: `make test race`. Smoke: `go test ./cmd/dude -run TestE2E_Walker` passes on linux; same target on macOS CI (build-tag aware) passes the non-linux subset.

### Milestone 6 — Polish + DoD pass

- One pass through `grep -rn "AIDEV-" .` to confirm anchors are accurate, no stale references.
- Update `CHANGELOG.md` per § 4.12.
- Run every DoD item in § 6 manually, including the cross-walker matrix.
- Verify `./dude --help` lists `--walker`.
- Optional: build with `-trimpath -ldflags='-s -w'` to confirm size delta from the new dep is minimal (`golang.org/x/sys/unix` adds ~50 KiB of statx symbols; acceptable).
- Push, verify CI green (linux runner exercises both walkers; macOS runner exercises only stdlib via build-tag gating).

---

## 6. Definition of Done

Each item must hold:

- [ ] `make build` produces `./dude` with `--walker` listed in `--help` alongside Phase 1+2+3 flags.
- [ ] `make fmt-check tidy-check vet test race lint` all pass.
- [ ] Every Phase 1, 2, and 3 fixture **still** passes `Oracle.Predict` round-trip in disk and apparent modes under both `--walker=stdlib` and `--walker=linux` (linux-only for the latter). Phase 4 must not regress earlier phases.
- [ ] **`internal/walk/coord` extraction**: stdlib walker's behavior is byte-identical before and after M1 (verified by running the Phase 3 13-combo matrix and diffing against the pre-M1 baseline).
- [ ] **`internal/walk/linux` package** exists, build-tagged `//go:build linux`. `go vet ./...` clean on linux; `go vet ./...` on macOS does not attempt to compile it.
- [ ] **`linux.NewWalker()`** returns a `*Walker` that satisfies the `walk.Walker` interface (including the four callback setters added in M3).
- [ ] **Raw `getdents64`**: linux walker uses `unix.Getdents(fd, buf)` directly into a reusable 64 KiB buffer; no `os.File.ReadDir` call in `internal/walk/linux/*.go`.
- [ ] **`unix.Statx` with minimal field mask**: every per-entry stat call uses `mask = STATX_TYPE | STATX_MODE | STATX_NLINK | STATX_INO | STATX_SIZE | STATX_BLOCKS` (and no other bits); flag pair `AT_STATX_SYNC_AS_STAT | AT_SYMLINK_NOFOLLOW` for default-mode, just `AT_STATX_SYNC_AS_STAT` for `-L` target follow. Verified by reading `internal/walk/linux/statx.go`'s `statxMask` constant.
- [ ] **`stx_mask` post-call validation**: after every successful `unix.Statx` call, `statAt` checks `out.Mask & requiredStatxFields == requiredStatxFields` and returns `errStatxIncomplete` otherwise. The walker maps `errStatxIncomplete` to `runningErrs.Other++` (via `classifyMetadataErr`'s default branch) so unusual filesystems that drop mask bits don't silently produce zero-byte accounting.
- [ ] **Per-worker reusable buffers**: `[getdentsBufSize]byte` (64 KiB) and `unix.Statx_t` are allocated **once per worker** (in `workerLoop`'s local-variable preamble) and reused across every directory that worker processes. **No `sync.Pool`** for either. Verified by source review (no `getdentsBuf := make(...)` inside `processJob` or `processDirent`); the benchmark in § 4.10 additionally surfaces the per-entry allocation profile via `b.ReportAllocs()` for regression detection.
- [ ] **`--walker=auto|linux|stdlib`** flag wired. Default `auto`. Resolution: `auto → linux` on linux, `auto → stdlib` elsewhere. `linux` on non-linux → exit 1 with the documented error text. Invalid value → exit 1 with the documented error text.
- [ ] **`linuxWalkerAvailable()`** matches `runtime.GOOS == "linux"`. The `internal/walk/linux` package is NOT imported on non-linux builds (verified by `go list -deps ./cmd/dude` on macOS not including `internal/walk/linux`).
- [ ] **Cross-walker conformance** (the headline DoD item): for every fixture and every Phase 3 bit-identity combo, `dude --walker=stdlib --json` and `dude --walker=linux --json` produce **byte-identical stable-subset JSON** (post-`render.StripVolatile`). Tested across all 16 fixtures × 13 combos = 208 cross-walker assertions; linux-only (`testing.Short()` and `runtime.GOOS == "linux"` gates).
- [ ] **Phase 3 bit-identity matrix still passes** under `--walker=linux` AND under `--walker=stdlib` independently. 16 fixtures × 13 combos × 10 reruns = 2,080 invocations per walker.
- [ ] **`--walker=auto` default behavior**: on linux, `dude --json /tmp` and `dude --walker=linux --json /tmp` produce byte-identical stable-subset JSON.
- [ ] **Cancellation under `linux`**: SIGINT mid-walk → exit 2 + `(interrupted)` footer + `goleak.VerifyNone(t)` clean.
- [ ] **Error path parity**: every error class (root EACCES, root ENOENT, root other I/O, non-root EACCES open, non-root mid-readdir EACCES, ENOENT race, broken `-L` symlink, `-L` cycle, malformed dirent) produces the same DirBatch shape and same error counts under linux as under stdlib. Tested per error class with a fixture exercising it.
- [ ] **`-L` / `-x` / `-l` semantics identical** under both walkers. Confirmed **explicitly** by `TestE2E_WalkerConformanceTraversalFlags` (§ 4.9 test 4), which runs the Phase 2 fixture suite under both walkers for each of: `-L`, `-l`, `-x`, `-L -x` (cross-device resolved target), `-x` cross-device non-directory retention, `-l --shallow`. The Phase 3 13-combo matrix does NOT cover Phase 2 traversal flags, so this is its own gate.
- [ ] **Lower per-entry allocation in the hot path than stdlib**: `BenchmarkWalkerLinux`'s `allocs/op` figure is strictly less than `BenchmarkWalkerStdlib`'s on the same fixture (tracked goal; not a CI gate — recorded informally in `bench/BENCHMARKS.md` when run on a dedicated host). The absolute floor is **not zero** — each `WalkRoot` call allocates the worker pool, the sink channel, a drain goroutine, and (per-entry) one `string(d_name)` plus amortized `[]model.Entry` grow. Absolute numbers vary by Go release; the cross-walker comparison is the invariant.
- [ ] **Tracked perf goal** (SPEC § 12): `dude --walker=linux` wall-clock against the reference dataset (~50k files / ~50 GiB) is **~3–5× faster than `du -sh`** on warm cache (informational; recorded on dedicated bench host, not CI-gated).
- [ ] **Benchmark harness** (`bench/walker_bench_test.go`) compiles under `-tags=benchwalk linux` and runs without crashing on a small (10k file) tree. Build-tag isolation: `go test ./bench/...` without `-tags=benchwalk` runs zero benchmarks (per Go test conventions).
- [ ] **Macos / non-linux build** still compiles: `GOOS=darwin go build ./...` succeeds; `GOOS=windows go build ./...` succeeds. Walker imports respect the build tag.
- [ ] **Fuzz tests** still clean (unchanged from Phase 3 — the new walker doesn't change the formatter / JSON renderer): `go test -fuzz=FuzzStripVolatile -fuzztime=10s ./internal/render`, `go test -fuzz=FuzzJSONRender -fuzztime=10s ./internal/render`, `go test -fuzz=FuzzFormat -fuzztime=10s ./internal/units`.
- [ ] **`--version` / `--help` / all Phase 1+2+3 flags still work** (regression check). `--help` lists `--walker` in the right section (Performance, per SPEC § 5).
- [ ] CHANGELOG updated; `PHASE_4.md` remains in repo (`git ls-files` shows it).
- [ ] CI workflow green; no new permission-broadening or skipped-test changes. Linux runner exercises both walkers; macOS runner exercises only stdlib (and confirms the linux walker is not imported).

---

## 7. Out of scope (explicitly)

- Anything listed in § 1 "Out of scope".
- io_uring backend (`internal/walk/uring`) — **Phase 5**.
- Inode-tracking optimization (skip leaf tracking when `nlink == 1` AND no `-L` AND CLI-verified non-overlapping roots) — SPEC § 15 open question.
- Per-component `..` existence verification (SPEC § 6.3 Phase 1 deviation; remains deferred).
- Restoring `-h, --human` shorthand binding (Phase 1–3 carry-forward continues).
- `sync.Pool` for per-worker buffers.
- macOS-specific syscall walker (`getattrlist`).
- Windows fast path.
- `meta.walker` field in user-facing JSON (in-test only).
- Recording perf numbers as CI gates (SPEC § 12: "tracked goals, not CI gates").

---

## 8. Anchor comments

Hot paths in Phase 4 that warrant `AIDEV-NOTE:`:

- `internal/walk/coord/coord.go` — extracted from stdlib in M1; same lock discipline, same in-flight invariant, same cancellation semantics; cross-walker contract.
- `internal/walk/linux/getdents.go` — `getdentsBufSize = 64 KiB` per-worker reusable buffer; `parseDirents` yield-callback to avoid intermediate slice allocation; `d_name` lifetime contract (points into caller's buffer; do not retain across next Getdents); `.` / `..` filter happens in the parser, not the worker.
- `internal/walk/linux/statx.go` — `statxMask` is the union of fields Phase 1+2+3 actually consume (smaller than `STATX_BASIC_STATS | STATX_BLOCKS` by omitting times/uid/gid); **post-call `stx_mask` validation** against `requiredStatxFields` (statx(2) may clear bits on success on unusual filesystems — we return `errStatxIncomplete` rather than silently trusting zero-valued accounting fields); `statxFileInfo` adapter implements only methods that `classifyKind`/`entryBytes` call, with `ModTime()` panic to catch contract drift; `statInfo` is linux-walker-local (not exported) because the stdlib walker has its own `statInfo` taking `fs.FileInfo`.
- `internal/walk/linux/walker.go` — per-worker reusable buffers (getdentsBuf + statxBuf) allocated once on `workerLoop` entry and reused across every directory (Go's escape analysis decides stack-vs-heap; the contract is once-per-worker, not "stack-resident"); intentional duplication of `handleOpenErr` / `handleReaddirErr` / `classifyMetadataErr` / `pushSubdirs` / `sendBatch` / `classifyKind` / `buildEntry` / `entryBytes` / `dirBytes` / `isPermDenied` / `isNotFound` / `emitBrokenSymlinkErr` / `isCycle` between stdlib and linux walker — conformance tests are the regression gate; **`O_NOFOLLOW` is deliberately omitted** from the dir open so symlink-to-dir DirJobs walk the target (the entry-level resolver already validated the kind); cancellation check inside `parseDirents` callback so huge dirs respond to cancel without finishing parsing first; malformed-dirent path bumps `Other` exactly once via `handleReaddirErr`'s default classifier (not at the parse site).
- `cmd/dude/walker_linux.go` / `walker_other.go` — build-tag wall around `internal/walk/linux` import; `linuxWalkerAvailable()` is the runtime guard; the non-linux constructor returns `nil` (callers MUST check `linuxWalkerAvailable()` first, but in practice `resolveWalker` in main.go is the user-facing gate that rejects `--walker=linux` at flag-validation time).
- `cmd/dude/main.go` — `resolveWalker` runs at validation time so the resolved name is stable for the rest of `runDude`; `--walker=linux` on non-linux exits 1 at validation, never reaches dispatch.
- `bench/walker_bench_test.go` — build-tagged `//go:build linux && benchwalk` so CI doesn't run benchmarks; bench tree cached under `$BENCH_TMP` to amortize generation cost; `b.ReportAllocs()` surfaces the per-entry allocation profile.

Grep with `grep -rn "AIDEV-" .` before any work in those areas.

---

## 9. Verification commands (final pass)

After Milestone 6, run these in order. All should succeed on a linux host (steps marked LINUX-ONLY); the macOS smoke tests run a subset.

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
./dude --help               # expect: usage block, including --walker
./dude --help | grep -- '--walker'   # expect: --walker auto|linux|stdlib

# Walker selection
./dude --walker=stdlib /tmp           # expect: same output as Phase 1+2+3
./dude --walker=linux /tmp            # LINUX-ONLY: same accounting; raw getdents/statx
./dude --walker=auto /tmp             # expect: same as --walker=linux on linux
./dude --walker=foo /tmp; echo $?     # expect: exit code 1
./dude --walker=foo /tmp 2>&1 | grep 'invalid --walker'  # expect: documented error

# LINUX-ONLY: walker non-availability check on a non-linux build is covered by CI
# (macOS runner asserts that `dude --walker=linux /tmp` exits 1 with the
# "only available on linux" message). On linux this can't be reproduced
# without GOOS=darwin go build.

# Phase 3 sanity under both walkers
for w in stdlib linux; do
    ./dude --walker=$w --tree --depth=2 /tmp                # walker-respecting tree output
    ./dude --walker=$w --histo=all --json /tmp | jq '.histograms | keys'   # ["size","ext","tree"]
done

# Cross-walker JSON byte-identity (LINUX-ONLY)
./dude --walker=stdlib --json /tmp > /tmp/dude.stdlib.json
./dude --walker=linux  --json /tmp > /tmp/dude.linux.json
diff <(jq 'del(.started_at, .elapsed_ms)' /tmp/dude.stdlib.json) \
     <(jq 'del(.started_at, .elapsed_ms)' /tmp/dude.linux.json)
# Expect: no diff. The stable-subset JSON is byte-identical across walkers.

# Cross-walker bit-identity across the Phase 3 13-combo matrix (LINUX-ONLY)
for combo in '' '--bytes' '--apparent-size' '--bytes --apparent-size' \
             '--shallow' '--si' '--sort=name' '--sort=count' '--reverse' \
             '--sort=name --reverse' \
             '--bars' '--tree --depth=3' '--histo=all'; do
    # shellcheck disable=SC2086
    ./dude --walker=stdlib --json $combo /var/log > "/tmp/x.sl.${combo// /_}.json"
    # shellcheck disable=SC2086
    ./dude --walker=linux  --json $combo /var/log > "/tmp/x.lx.${combo// /_}.json"
    diff <(jq 'del(.started_at, .elapsed_ms)' "/tmp/x.sl.${combo// /_}.json") \
         <(jq 'del(.started_at, .elapsed_ms)' "/tmp/x.lx.${combo// /_}.json") \
         || { echo "combo=$combo not walker-conformant"; exit 1; }
done
# Expect: no diffs for any combo.

# Per-walker bit-identity rerun (LINUX-ONLY for linux walker; both elsewhere)
for w in stdlib linux; do
    for i in 1 2 3 4 5 6 7 8 9 10; do
        ./dude --walker=$w --json --tree --depth=3 --histo=all --bytes /var/log \
            > "/tmp/rerun.$w.$i.json"
    done
    for i in 2 3 4 5 6 7 8 9 10; do
        diff <(jq 'del(.started_at, .elapsed_ms)' "/tmp/rerun.$w.1.json") \
             <(jq 'del(.started_at, .elapsed_ms)' "/tmp/rerun.$w.$i.json") \
             || { echo "walker=$w rerun=$i not deterministic"; exit 1; }
    done
done

# Cancellation under linux walker (LINUX-ONLY)
( ./dude --walker=linux --tree /home & PID=$!; sleep 0.2; kill -INT $PID; wait $PID; echo "exit=$?" ) \
    | grep -q "exit=2"
# Expect: exit code 2 on SIGINT mid-walk under --walker=linux.

# Conformance E2E
go test ./cmd/dude -run TestE2E_Walker -v
# Expect: all walker-conformance tests pass.

# goleak under linux walker
go test ./internal/walk/linux -race -run TestCancellation -v
# Expect: clean (no leaked goroutines).

# Fuzz tests (unchanged from Phase 3 — formatter / JSON not touched by Phase 4)
go test -fuzz=FuzzStripVolatile -fuzztime=10s ./internal/render
go test -fuzz=FuzzJSONRender -fuzztime=10s ./internal/render
go test -fuzz=FuzzFormat -fuzztime=10s ./internal/units
# Expect: no crashes, no diff failures.

# Macos build-only smoke (run from CI; manual via GOOS=darwin go build ./...)
GOOS=darwin go build ./...     # expect: succeeds; internal/walk/linux not imported
GOOS=windows go build ./...    # expect: succeeds
# (The macOS runner additionally runs ./dude --walker=linux /tmp 2>&1 | grep 'only available on linux'.)

# Benchmarks (manual; not part of CI)
# Requires a dedicated bench host. Skip from CI.
go test -tags=benchwalk -bench=BenchmarkWalker -benchmem ./bench/...
# Expect: BenchmarkWalkerLinux's allocs/op is 0 (or close to fixed setup); throughput meets SPEC § 12 tracked goals.

# CI (push the branch)
git push origin <branch>
# Then verify the GitHub Actions run is all green on linux AND macos.
```

If all of the above passes, Phase 4 is done. Proceed to drafting PHASE_5.md (Stretch: `io_uring` backend behind `//go:build linux && uring`).
