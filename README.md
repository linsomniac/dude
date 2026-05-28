# dude

Fast, parallel disk-usage analysis in Go — a `du` replacement that
saturates your CPU or disk (whichever is the bottleneck) and prints
scannable, sorted output by default.

```
$ dude /var/log
 12.3 GiB  /var/log/journal
  4.1 GiB  /var/log/audit
  1.2 GiB  /var/log/syslog
────────────────────────────────────────
 18.9 GiB total · 41,231 files · 2,310 dirs · 1.4s
```

## Features

- **Parallel walk.** A bounded worker pool keeps the kernel's syscall
  queue full instead of walking one directory at a time.
- **Three walker backends** behind one interface (`--walker`):
  - `stdlib` — `os.ReadDir` + `os.Lstat`; builds and runs anywhere.
  - `linux` — `getdents64` + `statx`, skipping the per-entry stat when
    the dirent already carries the file type. Default on Linux.
  - `uring` — `io_uring` with batched `statx` submission. Linux-only,
    opt-in at build time (`-tags=uring`) and runtime (`--io-uring`).
- **`du`-compatible semantics.** Disk usage (`st_blocks×512`) by
  default; `-x` to stay on one filesystem, `-L` to follow symlinks
  (with cycle protection), `-l` to count each hardlink. `(dev,inode)`
  dedup is on by default.
- **Readable output.** Sorted by size descending, human-readable IEC
  units, `--top N`, optional `--tree`, inline `--bars`.
- **Light analytics.** `--histo=size|ext|tree|all` appends file-size,
  per-extension, and depth/fanout breakdowns.
- **Scripting.** `--json` emits a stable schema; `--bytes` / `--si`
  control units; `--color` and the progress UI auto-detect a TTY.
- **Polite errors.** Permission-denied entries are counted and
  summarized once, not spewed line-by-line (use `--verbose` for the
  full list).

## Build

Requires Go ≥ 1.26.

```sh
make build              # ./dude (stdlib + linux walkers)
make build-uring        # adds the io_uring walker (-tags=uring)
```

Without the `uring` build tag the `--io-uring` flag is accepted but
reports that the backend wasn't compiled in.

## Usage

```
dude [flags] [path...]
```

With no path, scans the current directory. Multiple paths are reported
as separate sections.

```sh
dude                          # current dir, sorted by size
dude --top 20 /home           # 20 biggest entries
dude --tree --depth 2 /var    # indented hierarchy, 2 levels
dude --histo=all /usr/lib     # size + extension + tree histograms
dude --json --bytes . > du.json
dude --walker=uring -x /       # io_uring backend, one filesystem
```

Tree output:

```
$ dude --tree --depth 2 ./cmd
SIZE  PATH
184.0 KiB  ./cmd
└── 180.0 KiB  dude
    ├── 48.0 KiB  e2e_test.go
    ├── 48.0 KiB  main_test.go
    └── 28.0 KiB  main.go
```

Run `dude --help` for the full flag reference.

## Status

Phases 0–5 of [SPEC.md](./SPEC.md) are implemented: the parallel walker,
`du` flag parity, JSON/color/progress, tree and histogram views, the
Linux `getdents64`/`statx` fast path, and the `io_uring` backend.

Throughput benchmarking on the SPEC § 12 reference dataset (1M files /
50k dirs) is pending a dedicated bench host; see
[bench/BENCHMARKS.md](./bench/BENCHMARKS.md) for the harness and the
`du -sh` comparison recipe.

The design and per-phase implementation plans live alongside this file:
[SPEC.md](./SPEC.md) and `PHASE_0.md` … `PHASE_5.md`.

## License

[Creative Commons CC0 1.0 Universal](./LICENSE) — public domain
dedication.
