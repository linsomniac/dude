//go:build linux && uring

// Package uring implements the Phase 5 uring walker: an alternative
// linux walker that uses io_uring to submit per-directory batches of
// IORING_OP_STATX SQEs instead of one synchronous unix.Statx per
// dirent.
//
// The walker satisfies the same walk.Walker interface as the stdlib
// and linux walkers, produces byte-identical stable-subset JSON for
// the same input (SPEC § 11.3, PHASE_5.md § 6 DoD), and falls back
// silently to the linux walker if the kernel lacks io_uring support
// at runtime (PHASE_5.md § 4.10).
//
// AIDEV-NOTE: Phase 5 is a stretch milestone with a decision gate at
// M6 (see PHASE_5.md). If the SPEC § 12 tracked-goal threshold is
// not met on the reference dataset, this package stays in-tree but
// the CHANGELOG documents that --io-uring is "available but not
// recommended."
package uring
