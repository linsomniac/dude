//go:build linux && uring

package main

import (
	"testing"

	"github.com/jafo/dude/internal/iouring"
)

// e2eUringEnabled is true in test binaries built WITH -tags=uring.
// The e2e TestMain reads this to decide whether to pass -tags=uring
// when compiling the production dude binary; cross-walker tests use
// it to decide whether to include "uring" in the conformance set.
const e2eUringEnabled = true

// requireE2EUringActuallyAvailable skips the calling test if the host
// kernel can't actually run io_uring (pre-5.6, seccomp-blocked, etc.).
// Without this check, the cross-walker tests would silently exercise
// the linux-walker fallback under --walker=uring / --io-uring and
// pass — claiming uring coverage that wasn't actually run. Codex M5
// finding #2.
//
// This is a Skip (not Fatal): on CI runners that fail the probe we
// still want the rest of the test suite to run. CI configurations
// that intend to validate uring should gate the build environment
// (sufficient kernel, no seccomp filter) and observe the skip count.
func requireE2EUringActuallyAvailable(t *testing.T) {
	t.Helper()
	if !iouring.Probe() {
		t.Skipf("io_uring + IORING_OP_STATX not available on this host; skipping uring-specific e2e validation")
	}
}
