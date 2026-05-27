# Benchmarks

Recorded numbers from `bench/walker_bench_test.go` +
`bench/walker_bench_uring_test.go`. Operator-run on a dedicated bench
host; CI does not exercise these. See `PHASE_5.md` § 5 M6 for the
Phase 5 decision-gate framework.

## How to run

Generate the SPEC § 12 reference dataset (~1M files in ~50k dirs,
~50 GiB total) and benchmark all three walkers:

```sh
BENCH_FILES=1000000 BENCH_DIRS=50000 BENCH_FILE_BYTES=51200 \
BENCH_TMP=/path/to/bench/host/fast/ssd/dude-bench-tree \
go test -tags=benchwalk,uring -bench=BenchmarkWalker -benchmem ./bench/...
```

For a smaller smoke run (10k files, 500 dirs):

```sh
go test -tags=benchwalk,uring -bench=BenchmarkWalker -benchmem ./bench/...
```

## SPEC § 12 reference-dataset run

| Walker  | Wall (ns/op) | Allocs (B/op) | Allocs (/op) | Notes |
| ------- | -----------: | ------------: | -----------: | ----- |
| stdlib  |          TBD |           TBD |          TBD | os.ReadDir + os.Lstat |
| linux   |          TBD |           TBD |          TBD | unix.Getdents + unix.Statx |
| uring   |          TBD |           TBD |          TBD | io_uring batched IORING_OP_STATX |

| Comparison         | Speedup | Goal | Verdict |
| ------------------ | ------: | ---: | ------- |
| linux vs stdlib    |     TBD | ~2×  | TBD     |
| uring vs linux     |     TBD | 1.4× | TBD (Outcome A if ≥ 1.4×, else B) |
| uring vs `du -sh`  |     TBD | 5-8× | TBD (tracked goal per SPEC § 12) |

## Phase 5 decision-gate outcome

**Outcome:** TBD (operator to fill in).

- If `uring vs linux ≥ 1.4×` warm: **Outcome A (ship)**. `--io-uring`
  becomes the recommended flag for fanout-heavy trees; the `--help`
  text wording is updated accordingly.
- Else: **Outcome B (available, not recommended)**. The package
  stays in-tree behind `--io-uring`; the `--help` text gains a
  "not recommended" qualifier pointing here.

## Notes from the smoke run

A 1-iteration smoke on a 500-file / 20-dir tree (local SSD, Linux
6.18.31, Intel i5-7200U @ 2.50GHz, 4 cores):

| Walker  | Wall (ns/op) | Allocs (B/op) | Allocs (/op) |
| ------- | -----------: | ------------: | -----------: |
| stdlib  |    1,077,325 |       334,592 |        3,033 |
| linux   |      719,674 |       409,552 |        2,327 |
| uring   |    1,347,671 |       957,616 |        2,350 |

Uring is **slower** on this tiny fixture because the per-WalkRoot
overhead (mmap of three io_uring rings, syscall to set them up) is
not amortized over enough entries. The decision gate must run on the
SPEC § 12 reference dataset (1M+ files); these numbers are smoke
only.
