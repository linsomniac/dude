// Package coord owns the per-WalkRoot coordinator that schedules DirJob
// values across the worker pool. It is the shared substrate for both the
// portable stdlib walker (internal/walk/stdlib) and the Linux fast-path
// walker (internal/walk/linux). SPEC.md § 6.2 owns the contract.
//
// AIDEV-NOTE: Phase 4 extracted this from internal/walk/stdlib so both
// walker implementations share one tested coordinator. The behavior is
// byte-identical to the Phase 3 stdlib implementation — same lock
// discipline, same in-flight invariant, same cancellation semantics. The
// only changes were exports (Coordinator instead of coordinator, New
// instead of newCoordinator, etc.) for cross-package use.
package coord
