//go:build linux

// Package linux is the Phase 4 Linux fast-path filesystem walker. It
// implements the walk.Walker contract (internal/walk/walker.go) using
// raw unix.Getdents on a per-worker reusable 64 KiB buffer and
// unix.Statx with a minimal field mask. The control flow (open ->
// stream entries -> 4096-flush -> final batch -> push subdirs) is
// byte-for-byte the same as the stdlib walker; the only divergence is
// in how dirents are read (no Go os.DirEntry allocation) and how stat
// is fetched (no per-call fs.FileInfo allocation).
//
// Both walkers share the per-WalkRoot coordinator from internal/walk/coord.
//
// Build constraint: //go:build linux. The CLI (cmd/dude) imports this
// package only on linux via the walker_linux.go / walker_other.go split
// (PHASE_4.md § 4.6 / § 4.7).
//
// SPEC.md § 6.2 (walker contract), § 6.3 (stat layer), § 11.3 (walker
// conformance via normalized JSON), § 12 (tracked perf goals), § 14
// (golang.org/x/sys dependency).
package linux
