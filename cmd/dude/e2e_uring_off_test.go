//go:build linux && !uring

package main

import "testing"

// e2eUringEnabled is false in test binaries built WITHOUT -tags=uring.
// The e2e TestMain reads this to decide whether to pass -tags=uring
// when compiling the production dude binary; cross-walker tests use
// it to decide whether to include "uring" in the conformance set.
const e2eUringEnabled = false

// requireE2EUringActuallyAvailable is a no-op on no-tag builds — the
// cross-walker tests already skip uring entirely via
// conformanceWalkers(). The function exists so e2e tests don't need
// their own //go:build branch to skip the probe call.
func requireE2EUringActuallyAvailable(t *testing.T) {
	t.Helper()
	t.Skipf("uring backend not built into test binary; rebuild with -tags=uring to exercise this path")
}
