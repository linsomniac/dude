// Package walk hosts filesystem-walker implementations (stdlib in Phase 1,
// linux in Phase 4, uring in Phase 5). The Walker interface (WalkRoot) and
// the coordinator-owned unbounded job queue live here. See SPEC.md § 6.2 and § 6.3.
package walk
