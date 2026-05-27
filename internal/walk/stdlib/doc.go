// Package stdlib is the Phase 1 portable walker built on the Go standard
// library (`(*os.File).ReadDir`, `os.Lstat`). A coordinator-owned unbounded
// FIFO + N workers per WalkRoot call, matching SPEC.md § 6.2.
package stdlib
