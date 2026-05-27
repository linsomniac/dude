//go:build !linux

package main

// e2eUringEnabled: uring is linux-only; non-linux builds always have
// the uring walker absent. This file keeps the constant defined on
// non-linux GOOS so cross-platform tests compile.
const e2eUringEnabled = false
