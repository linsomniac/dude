//go:build !linux

package main

import "testing"

// e2eUringEnabled: uring is linux-only; non-linux builds always have
// the uring walker absent. This file keeps the constant defined on
// non-linux GOOS so cross-platform tests compile.
const e2eUringEnabled = false

// requireE2EUringActuallyAvailable is a Skip on non-linux — there's
// no uring there.
func requireE2EUringActuallyAvailable(t *testing.T) {
	t.Helper()
	t.Skipf("uring is linux-only; current GOOS does not support it")
}
