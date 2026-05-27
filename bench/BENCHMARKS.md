# Benchmarks

Recorded numbers from `bench/walker_bench_test.go` +
`bench/walker_bench_uring_test.go`. Operator-run on a dedicated bench
host; CI does not exercise these. See `PHASE_5.md` § 5 M6 for the
Phase 5 decision-gate framework.

## ⚠️ Data-loss warning

The benchmark fixture generator calls `os.RemoveAll(BENCH_TMP)` when
the marker doesn't match (or the marker is absent). **Set `BENCH_TMP`
to a disposable directory only.** Never point it at `/`, `$HOME`,
the repo root, or any directory containing files you want to keep.

Phase 5 M6 added a code-level guard: the bench refuses to
`os.RemoveAll` a non-empty `BENCH_TMP` that lacks
`.dude-bench-marker` unless `BENCH_FORCE=1` is set. The guard fires
a `b.Fatalf` with a descriptive message before any deletion.

## How to run

### Walker microbenchmarks (Go `b.N` loops)

Generate the SPEC § 12 reference dataset (~1M files in ~50k dirs,
~50 GiB total) on a dedicated fast SSD path:

```sh
BENCH_FILES=1000000 BENCH_DIRS=50000 BENCH_FILE_BYTES=51200 \
BENCH_TMP=/mnt/bench-ssd/dude-bench-tree \
go test -tags=benchwalk,uring -bench=BenchmarkWalker -benchmem ./bench/...
```

For a smaller smoke run (10k files, 500 dirs) — the M5 default:

```sh
go test -tags=benchwalk,uring -bench=BenchmarkWalker -benchmem ./bench/...
```

The tunable env vars:

| Var | Default | Meaning |
| --- | --- | --- |
| `BENCH_FILES` | 10000 | total file count |
| `BENCH_DIRS` | 500 | total dir count |
| `BENCH_FILE_BYTES` | 4096 | bytes per file |
| `BENCH_TMP` | `$TMPDIR/dude-bench-tree` | fixture root (must be disposable) |
| `BENCH_REGENERATE` | unset | set to `1` to force regen |
| `BENCH_FORCE` | unset | set to `1` to override the non-empty-dir guard |

### `du -sh` comparison (wall-clock vs the system tool)

Once the fixture has been generated (the walker microbenchmark above
both regenerates and caches it), the operator times each tool against
the SAME tree:

```sh
TREE=/mnt/bench-ssd/dude-bench-tree

# Cold cache: drop pagecache between runs (needs root).
sync && echo 3 > /proc/sys/vm/drop_caches
time du -sh $TREE
time ./dude --walker=linux -B1 $TREE >/dev/null
time ./dude --walker=uring -B1 $TREE >/dev/null

# Warm cache: re-run after the first pass to compare with hot inode/page cache.
time du -sh $TREE
time ./dude --walker=linux -B1 $TREE >/dev/null
time ./dude --walker=uring -B1 $TREE >/dev/null
```

The walker microbenchmark numbers (above) measure pure walker cost
(no rendering); the `du -sh` comparison measures end-to-end wall-clock
including the reducer + flat-formatter render.

## SPEC § 12 reference-dataset results

### Walker microbenchmarks

| Walker  | Wall (ns/op) | Allocs (B/op) | Allocs (/op) | Notes |
| ------- | -----------: | ------------: | -----------: | ----- |
| stdlib  |          TBD |           TBD |          TBD | os.ReadDir + os.Lstat |
| linux   |          TBD |           TBD |          TBD | unix.Getdents + unix.Statx |
| uring   |          TBD |           TBD |          TBD | io_uring batched IORING_OP_STATX |

### Walker speedup ratios (microbenchmark)

| Comparison         | Speedup | Tracked goal | Verdict |
| ------------------ | ------: | -----------: | ------- |
| linux / stdlib     |     TBD |          ~2× | TBD     |
| uring / linux      |     TBD |        1.4×  | TBD (Outcome A if ≥ 1.4×, else B) |

### End-to-end wall-clock vs `du -sh`

| Tool                  | Cold cache | Warm cache |
| --------------------- | ---------: | ---------: |
| `du -sh`              |        TBD |        TBD |
| `dude --walker=linux` |        TBD |        TBD |
| `dude --walker=uring` |        TBD |        TBD |

| Comparison              | Cold | Warm | Tracked goal (SPEC § 12) |
| ----------------------- | ---: | ---: | -----------------------: |
| linux / `du -sh`        |  TBD |  TBD |          ~1.5–2× / ~3–5× |
| uring / `du -sh`        |  TBD |  TBD |          ~2–3× / ~5–8×   |

## Phase 5 decision-gate outcome

**Outcome:** TBD (operator to fill in).

- If `uring vs linux ≥ 1.4×` warm: **Outcome A (ship)**. `--io-uring`
  becomes the recommended flag for fanout-heavy trees; the `--help`
  text wording is updated accordingly.
- Else: **Outcome B (available, not recommended)**. The package
  stays in-tree behind `--io-uring`; the `--help` text gains a
  "not recommended" qualifier pointing here.

## Smoke-run reference (M5 development host)

Numbers from a 1-iteration smoke on a tiny fixture, recorded during
Phase 5 M5 development. **Not** the M6 decision-gate run — included
only as a sanity check that the bench harness produces sane output.

```sh
# Reproduce the smoke numbers (note the explicit small fixture):
BENCH_FILES=500 BENCH_DIRS=20 BENCH_REGENERATE=1 \
go test -tags=benchwalk,uring -bench=BenchmarkWalker \
        -benchmem -benchtime=1x ./bench/...
```

Host: local SSD, Linux 6.18.31, Intel i5-7200U @ 2.50GHz, 4 cores.
Fixture: 500 files distributed across 20 dirs (level-1 + level-2 mix).

| Walker  | Wall (ns/op) | Allocs (B/op) | Allocs (/op) |
| ------- | -----------: | ------------: | -----------: |
| stdlib  |    1,077,325 |       334,592 |        3,033 |
| linux   |      719,674 |       409,552 |        2,327 |
| uring   |    1,347,671 |       957,616 |        2,350 |

Uring is **slower** on this fixture because the per-WalkRoot
overhead (mmap of three io_uring rings, syscall to set them up,
ring-deinit) is not amortized over enough entries. The decision
gate must run on the SPEC § 12 reference dataset (1M+ files); these
numbers are smoke only.
