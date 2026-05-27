//go:build linux && !uring

package main

// e2eUringEnabled is false in test binaries built WITHOUT -tags=uring.
// The e2e TestMain reads this to decide whether to pass -tags=uring
// when compiling the production dude binary; cross-walker tests use
// it to decide whether to include "uring" in the conformance set.
const e2eUringEnabled = false
