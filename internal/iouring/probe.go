//go:build linux && uring

package iouring

import (
	"golang.org/x/sys/unix"
)

// rootCStr is the null-terminated path used by Probe. Module-level so
// its address is stable for the duration of the probe SQE.
var rootCStr = [...]byte{'/', 0}

// Probe reports whether io_uring AND the IORING_OP_STATX opcode are
// available on the current kernel.
//
// Verifies BOTH:
//  1. io_uring_setup itself works (the base interface is available
//     — not ENOSYS, not EPERM under seccomp).
//  2. IORING_OP_STATX is supported — submits one real statx SQE and
//     inspects the CQE's Res. Success means the opcode works;
//     -EINVAL/-EOPNOTSUPP means the opcode is unsupported (older
//     kernels may have io_uring without the statx op); any other
//     negative Res surfaces a kernel error we treat as unavailable.
//
// AIDEV-NOTE: Step 2 is load-bearing for correctness. A kernel with
// io_uring but without IORING_OP_STATX would return -EINVAL on every
// CQE — the walker's classifyMetadataErr would route every entry to
// per-entry Other counters and produce a "successful" walk with
// near-zero accounting. The opcode probe is the gate that prevents
// this; see PHASE_5.md § 1's "Runtime kernel probe" bullet.
//
// Phase 5 walkers call Probe at WalkRoot start. A failed probe
// triggers silent fallback to linux.Walker per SPEC § 13 Phase 5
// "runtime detection with silent fallback."
func Probe() bool {
	r, err := New(2)
	if err != nil {
		return false
	}
	defer r.Close()

	var out unix.Statx_t
	req := StatxRequest{
		Dirfd:    unix.AT_FDCWD,
		Path:     &rootCStr[0],
		Flags:    unix.AT_STATX_SYNC_AS_STAT,
		Mask:     0, // we don't need the data; we need the opcode to be honored
		Out:      &out,
		UserData: 1,
	}
	if err := r.SubmitStatxBatch([]StatxRequest{req}); err != nil {
		return false
	}
	var ok bool
	r.ReapCompletions(func(cqe CQE) bool {
		ok = cqe.Res == 0
		return true // drain the (single) CQE so the ring is clean
	})
	return ok
}
