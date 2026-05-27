//go:build !linux || !uring

package main

import (
	"github.com/jafo/dude/internal/walk"
)

// uringWalkerAvailable reports false on every (GOOS, tag)
// combination that isn't (linux, uring). resolveWalker uses this to
// reject --walker=uring / --io-uring at flag-validation time.
func uringWalkerAvailable() bool { return false }

// newUringWalker on non-uring builds returns nil. resolveWalker
// rejects --walker=uring / --io-uring before dispatch, so this
// function is never called on the happy path. It exists so main.go's
// dispatch compiles on every (GOOS, build-tag) combination.
func newUringWalker() walk.Walker { return nil }
