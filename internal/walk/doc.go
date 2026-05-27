// Package walk hosts filesystem-walker implementations:
//
//   - stdlib (Phase 1, all OSes):       os.ReadDir + os.Lstat
//   - linux  (Phase 4, //go:build linux): unix.Getdents + unix.Statx
//   - uring  (Phase 5, planned):         batched statx via io_uring
//
// The Walker interface lives in walker.go; the per-WalkRoot coordinator
// (shared substrate for all walker implementations) lives in
// internal/walk/coord. See SPEC.md § 6.2 and § 6.3.
package walk
