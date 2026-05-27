//go:build linux && uring

package main

// e2eUringEnabled is true in test binaries built WITH -tags=uring.
// The e2e TestMain reads this to decide whether to pass -tags=uring
// when compiling the production dude binary; cross-walker tests use
// it to decide whether to include "uring" in the conformance set.
const e2eUringEnabled = true
