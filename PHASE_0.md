# Phase 0 — Scaffold

> **Purpose:** stand up the empty repository — module, directory layout, CI, license, lint config, Cobra plumbing — with no functional walking/accounting code. Phase 1 starts adding behavior on top.
> **Reference:** [SPEC.md § 13](./SPEC.md) Phase 0 row.
> **Definition of Done:** see § 6.

---

## 1. Scope

In scope:
- `go.mod` with the right module path, Go floor, and a `toolchain` directive (§ 4.1).
- Directory tree for every internal package referenced by SPEC.md, each with a `doc.go`.
- `cmd/dude/main.go` wired to Cobra with `--version` (and Cobra-default `-v` shorthand, `--help`).
- `internal/version` package containing the version constant.
- `LICENSE` (Creative Commons CC0 1.0, byte-equal with the official plain-text source).
- `README.md` stub linking to SPEC.md.
- `CHANGELOG.md` with the Phase 0 entry.
- `.gitignore`.
- `Makefile` with the standard targets.
- `.golangci.yml` (golangci-lint **v2** syntax).
- `.github/workflows/ci.yml` — Linux lint+test+race+smoke, plus macOS build-only; runs on every push and PR.

Out of scope (leave for Phase 1):
- Walker implementation (`internal/walk/stdlib`).
- Reducer, console writer, progress, histograms, renderers.
- Any flag beyond `--version` / `--help`.
- Test fixtures (`internal/testfix`).
- Bench harness.

This file stays in-tree permanently as a historical record of the Phase 0 plan. Same convention will apply to PHASE_1.md, PHASE_2.md, etc.

---

## 2. Repo bootstrap

The working directory `/home/sean/aix/dude` is already a git repo. Phase 0 work happens on `main` (or a feature branch). Commits should be small and reviewable — at minimum one commit per **buildable milestone** (see § 5).

Verify before starting:
```sh
cd /home/sean/aix/dude
git status                # clean working tree
git log --oneline         # confirm starting state
```

---

## 3. Directory layout

```
.
├── .github/
│   └── workflows/
│       └── ci.yml
├── .gitignore
├── .golangci.yml
├── CHANGELOG.md
├── LICENSE
├── LICENSE.sha256
├── Makefile
├── PHASE_0.md            ← this file (stays in-tree)
├── README.md
├── SPEC.md               ← design doc, already present
├── cmd/
│   └── dude/
│       ├── doc.go
│       └── main.go
├── go.mod
├── go.sum
└── internal/
    ├── console/doc.go
    ├── errs/doc.go
    ├── histo/doc.go
    ├── model/doc.go
    ├── progress/doc.go
    ├── reduce/doc.go
    ├── render/doc.go
    ├── testfix/doc.go
    ├── units/doc.go
    ├── version/version.go
    └── walk/doc.go
```

Every internal package except `version` has only a `doc.go` for now (one-line `// Package X ...` matching its SPEC.md role).

---

## 4. File-by-file

### 4.1 `go.mod`

```
module github.com/jafo/dude

go 1.26

toolchain go1.26.0
```

- `go 1.26` is the **language floor**.
- `toolchain go1.26.0` tells the `go` command to fetch a 1.26 toolchain automatically if the user has only an older Go installed. This keeps Phase 0 buildable on machines with Go 1.21+ (when toolchain auto-download was introduced) without forcing a manual upgrade.

Concretely:

```sh
go mod init github.com/jafo/dude
# go mod init under Go 1.26 writes `go 1.25.0` (Go's compatibility rollback).
# Force the language directive to 1.26 AND pin the toolchain in one shot:
go mod edit -go=1.26 -toolchain=go1.26.0
go get github.com/spf13/cobra@latest
go mod tidy
```

Verify the resulting `go.mod` shows both `go 1.26` and `toolchain go1.26.0`. If either is missing, re-run `go mod edit`.

### 4.2 `internal/version/version.go`

```go
// Package version exposes the build version. Override at link time with:
//
//	-ldflags "-X github.com/jafo/dude/internal/version.Version=v0.1.0"
package version

// Version is the build version string. Default "0.0.0-dev" for unstamped builds.
var Version = "0.0.0-dev"
```

### 4.3 `internal/*/doc.go` files

Each is a single-line package comment summarizing its SPEC.md role. Example:

```go
// Package walk hosts filesystem-walker implementations (stdlib, linux, uring).
// See SPEC.md § 6.2 and § 6.3.
package walk
```

Apply the same pattern to `model`, `reduce`, `histo`, `render`, `units`, `progress`, `console`, `errs`, `testfix`.

### 4.4 `cmd/dude/main.go`

Cobra root command, no subcommands, `--version` flag (Cobra auto-binds `-v`).

> **Indentation:** when copying this snippet into the file, use **tabs**, not spaces — that's what `gofmt` and golangci-lint's `gofmt` formatter expect. The fenced block below uses tabs; ensure your editor preserves them.

```go
package main

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/jafo/dude/internal/version"
)

func main() {
	rootCmd := &cobra.Command{
		Use:   "dude [flags] [path...]",
		Short: "Fast parallel disk usage",
		Long:  "dude is a multithreaded du-like tool. See SPEC.md for the design.",
		// AIDEV-NOTE: Phase 0 is scaffold only — the command body is a stub.
		// Phase 1 wires CLI → walker → reducer → renderer.
		RunE: func(cmd *cobra.Command, args []string) error {
			return fmt.Errorf("not implemented yet — Phase 0 scaffold only")
		},
		SilenceUsage:  true,
		SilenceErrors: false,
	}

	rootCmd.Version = version.Version
	rootCmd.SetVersionTemplate("dude {{.Version}}\n")

	// Keep the Phase 0 CLI surface minimal: no auto-generated `completion` subcmd.
	rootCmd.CompletionOptions.DisableDefaultCmd = true

	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}
```

Setting `rootCmd.Version` makes Cobra register `--version` (with `-v` shorthand) automatically. Per SPEC.md v3.2.1, Phase 1's `--verbose` will be long-only — leaving `-v` free for `--version`.

### 4.5 `cmd/dude/doc.go`

```go
// Command dude is the CLI entry point. The actual behavior lives in
// internal/* packages; main.go only wires Cobra.
package main
```

### 4.6 `LICENSE`

Use the **official plain-text** source from Creative Commons, not the HTML legal-code page. Fetch once and commit; also commit a sha256 file so CI verifies byte-equality without depending on Creative Commons being reachable:

```sh
curl --fail --location --silent --show-error \
  https://creativecommons.org/publicdomain/zero/1.0/legalcode.txt \
  -o LICENSE

sha256sum LICENSE | awk '{print $1}' > LICENSE.sha256
```

Commit both `LICENSE` and `LICENSE.sha256`. CI re-runs `sha256sum LICENSE` and diffs against `LICENSE.sha256` (see § 4.12). This means CI does not depend on Creative Commons being reachable from the runner.

### 4.7 `README.md`

```markdown
# dude

Fast parallel disk usage in Go.

**Status:** Phase 0 (scaffold). Not usable yet.

See [SPEC.md](./SPEC.md) for the design. Implementation plans for each phase live alongside it: [PHASE_0.md](./PHASE_0.md), and future PHASE_N.md as work progresses.

## Build

    make build

## License

[Creative Commons CC0 1.0 Universal](./LICENSE) — public domain dedication.
```

### 4.8 `CHANGELOG.md`

```markdown
# Changelog

## [Unreleased]

### Phase 0 — Scaffold (in progress)
- Initial module, directory layout, Cobra wiring, CI, lint config, license.
- No functional walking or accounting yet.
```

### 4.9 `.gitignore`

```
# Build outputs
/dude
*.test
*.out

# Editor / OS junk
.DS_Store
.idea/
.vscode/

# Coverage
coverage.out
coverage.html
```

### 4.10 `Makefile`

```makefile
.PHONY: build test race lint vet tidy tidy-check fmt fmt-check clean

GO ?= go
PKG := ./...

build:
	$(GO) build -o dude ./cmd/dude

test:
	$(GO) test $(PKG)

race:
	$(GO) test -race $(PKG)

lint:
	golangci-lint run

vet:
	$(GO) vet $(PKG)

fmt:
	$(GO) fmt $(PKG)

# Fail if any file would be reformatted by `gofmt -s` (also catches simplifications,
# matching the formatters.settings.gofmt.simplify: true in .golangci.yml).
fmt-check:
	@out=$$(gofmt -s -l .); if [ -n "$$out" ]; then echo "gofmt -s reports diffs:"; echo "$$out"; exit 1; fi

tidy:
	$(GO) mod tidy

# Fail if `go mod tidy` would change go.mod or go.sum.
tidy-check:
	$(GO) mod tidy
	@git diff --exit-code go.mod go.sum

clean:
	rm -f dude coverage.out coverage.html
```

`bench` lands in Phase 4.

### 4.11 `.golangci.yml` (golangci-lint **v2** syntax)

```yaml
version: "2"

linters:
  default: none
  enable:
    - errcheck
    - govet
    - ineffassign
    - misspell
    - staticcheck
    - unused
  exclusions:
    rules:
      - path: _test\.go
        linters: [errcheck]

formatters:
  enable:
    - gofmt
  settings:
    gofmt:
      simplify: true
```

Notes:
- `gosimple` is folded into `staticcheck` in v2; don't list it.
- `gofmt` is a formatter in v2, not a linter.
- This config will be tightened in later phases as real code lands.

### 4.12 `.github/workflows/ci.yml`

```yaml
name: ci

on:
  push:            # every push, not only main, per SPEC.md § 11
  pull_request:

permissions:
  contents: read

jobs:
  test-linux:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v6
      - uses: actions/setup-go@v6
        with:
          go-version: '1.26'
          check-latest: true
          cache-dependency-path: go.sum
      - name: gofmt -s check
        run: |
          out=$(gofmt -s -l .)
          if [ -n "$out" ]; then
            echo "::error::gofmt -s reports diffs:"
            echo "$out"
            exit 1
          fi
      - name: go vet
        run: go vet ./...
      - name: go mod tidy check
        run: |
          go mod tidy
          git diff --exit-code go.mod go.sum
      - name: Build
        run: go build -o dude ./cmd/dude
      - name: --version smoke
        run: ./dude --version | grep -E '^dude '
      - name: Test
        run: go test ./...
      - name: Race
        run: go test -race ./...
      - name: LICENSE byte-check
        run: |
          expected=$(cat LICENSE.sha256)
          actual=$(sha256sum LICENSE | awk '{print $1}')
          if [ "$expected" != "$actual" ]; then
            echo "::error::LICENSE sha256 mismatch (expected $expected, got $actual)"
            exit 1
          fi
      - name: golangci-lint
        uses: golangci/golangci-lint-action@v9
        with:
          version: v2.12.2
          args: --timeout=5m

  build-macos:
    runs-on: macos-latest
    steps:
      - uses: actions/checkout@v6
      - uses: actions/setup-go@v6
        with:
          go-version: '1.26'
          check-latest: true
          cache-dependency-path: go.sum
      - name: Build (smoke)
        run: go build ./...
```

The macOS job is build-only; it catches `//go:build linux` mistakes without paying for full test runs. The `LICENSE byte-check` step asserts our file matches the canonical upstream every CI run — if Creative Commons ever modifies the plain-text version, we'll see the failure and can decide whether to refresh.

---

## 5. Tasks (ordered into buildable milestones)

Each milestone is a single commit. The repo must build (`make build`) and pass `make fmt-check vet test race` at the end of every milestone. Earlier milestones may not have all of those targets available yet — see notes.

### Milestone 1 — minimum buildable binary

Create in one commit:
- `go.mod` (via `go mod init github.com/jafo/dude`, then add `toolchain go1.26.0`).
- `cmd/dude/main.go` (with the Cobra stub from § 4.4).
- `cmd/dude/doc.go`.
- `internal/version/version.go`.
- `go.sum` (via `go mod tidy` after `go get github.com/spf13/cobra@latest`).
- `Makefile` (so `make build` works immediately).
- `.gitignore` (so the built binary doesn't pollute `git status`).

Verify:
```sh
make build
./dude --version    # expect: dude 0.0.0-dev
./dude --help       # expect: usage block
./dude /tmp; echo "exit=$?"   # expect: exit=1 with "not implemented yet"
```

### Milestone 2 — internal package skeleton

Create in one commit:
- `internal/{walk,model,reduce,histo,render,units,progress,console,errs,testfix}/doc.go` files.

Verify:
```sh
make build && make vet && make test
```
(Tests will report "no test files" for each new package — that's expected.)

### Milestone 3 — formatting and lint hygiene

Create in one commit:
- `.golangci.yml`.
- Add `fmt`, `fmt-check`, `tidy-check` targets to the Makefile if not done in M1.

Install golangci-lint v2.12.2 locally (`brew install golangci-lint` / official install script — pin the version) and verify:
```sh
make fmt-check
make tidy-check
make lint           # expect: no issues
```

### Milestone 4 — LICENSE, README, CHANGELOG

Create in one commit:
- `LICENSE` (fetched as in § 4.6).
- `LICENSE.sha256` (committed alongside; CI checks against it).
- `README.md`.
- `CHANGELOG.md`.

### Milestone 5 — CI

Create in one commit:
- `.github/workflows/ci.yml`.

Push to a feature branch, open a PR (or push to `main` if working solo), and verify the workflow runs green. The first run will establish the CI baseline.

---

## 6. Definition of Done

Each item must hold simultaneously:

- [ ] `make build` succeeds; binary `./dude` is produced.
- [ ] `make fmt-check` passes (no `gofmt` diffs).
- [ ] `make tidy-check` passes (no `go mod tidy` diffs).
- [ ] `make vet` passes.
- [ ] `make test` runs (it will report "no tests" for stub packages; this is fine).
- [ ] `make race` is clean.
- [ ] `make lint` reports zero issues.
- [ ] `./dude --version` prints `dude 0.0.0-dev`.
- [ ] `./dude -v` prints the same thing (Cobra-default shorthand).
- [ ] `./dude --help` prints a usage block. `completion` is **not** listed as a subcommand.
- [ ] `./dude /tmp` (or any path) exits 1 with the "not implemented yet" message.
- [ ] CI workflow passes on a PR push.
- [ ] CI's `LICENSE byte-check` step matches the upstream sha256.
- [ ] All files in § 3 exist and are non-empty.
- [ ] No package contains functional logic beyond the Cobra stub and the version constant.

---

## 7. Out of scope (explicitly)

These do **not** block Phase 0 completion:

- Walker implementation, even stub interfaces — `Walker` interface in `internal/walk` lands in Phase 1.
- `WalkOptions`, `DirBatch`, `Entry`, `RootSpec`, `DirJob`, `LeafResult`, `DirNode`, `inodeRec` — Phase 1 types.
- Any flag besides `--version`/`-v` and `--help`.
- Test files (`*_test.go`).
- `internal/testfix` content — Phase 1.
- Bench harness — Phase 4.
- Pre-commit hooks.
- Goroutine leak detection (`go.uber.org/goleak`) — Phase 1.

---

## 8. Anchor comments

Per the global convention, use `AIDEV-NOTE:`, `AIDEV-TODO:`, `AIDEV-QUESTION:` prefixes for inline notes that future implementers should `grep` for. Phase 0 has minimal code; the only place this naturally appears is the `RunE` stub in `main.go` (see § 4.4). Add more as code lands in later phases.

Before scanning files in later work, always start with:
```sh
grep -rn "AIDEV-" .
```

---

## 9. Verification commands (final pass)

After Milestone 5, run these in order. All should succeed:

```sh
# Hygiene
make fmt-check
make tidy-check
make vet
make lint

# Build & test
make build && ls -la ./dude
make test
make race

# Runtime sanity
./dude --version            # expect: dude 0.0.0-dev
./dude -v                   # expect: same as --version
./dude --help               # expect: usage block, no `completion` subcmd
./dude /tmp; echo "exit=$?" # expect: exit=1, message printed

# CI (push the branch)
git push origin <branch>
# Then verify the GitHub Actions run is all green.
```

If everything above passes, Phase 0 is done. Proceed to drafting PHASE_1.md.
