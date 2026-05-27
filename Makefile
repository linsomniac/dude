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
