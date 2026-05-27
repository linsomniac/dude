.PHONY: build build-uring test test-uring race race-uring lint vet vet-uring tidy tidy-check fmt fmt-check clean

GO ?= go
PKG := ./...

# URINGTAGS controls the -tags= argument for the uring-enabled targets.
# Default: enable the uring build tag. Users override via the dedicated
# `*-uring` targets (or set URINGTAGS=foo manually) — the bare targets
# stay tag-free, matching Phase 0-4 behavior.
URINGTAGS := uring

build:
	$(GO) build -o dude ./cmd/dude

# PHASE_5.md M4: confirm the -tags=uring compile path is exercised.
build-uring:
	$(GO) build -tags=$(URINGTAGS) -o dude-uring ./cmd/dude

test:
	$(GO) test $(PKG)

# PHASE_5.md M4: -tags=uring test path. The uring-only packages
# (internal/iouring, internal/walk/uring) compile under this target
# and exercise the io_uring code path on linux runners with IORING_OP_STATX.
test-uring:
	$(GO) test -tags=$(URINGTAGS) $(PKG)

race:
	$(GO) test -race $(PKG)

race-uring:
	$(GO) test -tags=$(URINGTAGS) -race $(PKG)

lint:
	golangci-lint run

vet:
	$(GO) vet $(PKG)

vet-uring:
	$(GO) vet -tags=$(URINGTAGS) $(PKG)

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
