//go:build linux && uring

package iouring

import (
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// StatxRequest is one entry in a batch. The kernel reads Path at
// execute time, so Path's underlying bytes MUST remain pinned (not
// GC'd, not overwritten) until SubmitStatxBatch returns.
//
// AIDEV-NOTE: SubmitStatxBatch is BLOCKING — it waits for ALL
// submitted SQEs to complete before returning. So the kernel never
// holds async pointer references into our memory after the syscall
// returns. The walker's per-worker pathBufs / statxOut buffers (see
// internal/walk/uring/walker.go) MUST still be heap-allocated (not
// stack) because the goroutine could otherwise grow its stack
// during the syscall — but pinner.go is NOT needed for heap-stable
// pointers. See PHASE_5.md § 1 "Buffer lifetime and pinning."
type StatxRequest struct {
	Dirfd    int32         // dirfd argument to statx(2)
	Path     *byte         // null-terminated path (pinned for the syscall's duration)
	Flags    int32         // statx flags (AT_SYMLINK_NOFOLLOW etc.)
	Mask     uint32        // statx mask (lxshared.StatxMask)
	Out      *unix.Statx_t // kernel writes here (heap-pinned for the syscall's duration)
	UserData uint64        // echoed in CQE for caller-side matching (batch-local index)
}

// SubmitStatxBatch prepares len(reqs) SQEs, then calls io_uring_enter
// to submit them all and wait for all completions. Blocking. Returns
// the number of CQEs the kernel reports ready.
//
// MUST NOT be called concurrently on the same Ring.
//
// AIDEV-NOTE: Combines submit + wait into one io_uring_enter syscall
// (toSubmit = len(reqs), minComplete = len(reqs), flags =
// IORING_ENTER_GETEVENTS). The round-trip reduction is the main
// uring win. Blocking semantics make the buffer lifetime contract
// safe without runtime.Pinner — the kernel holds no async pointers
// into our memory after the syscall returns.
func (r *Ring) SubmitStatxBatch(reqs []StatxRequest) (int, error) {
	if len(reqs) == 0 {
		return 0, nil
	}
	if uint32(len(reqs)) > r.params.SqEntries {
		return 0, fmt.Errorf("statx batch of %d exceeds ring depth %d", len(reqs), r.params.SqEntries)
	}

	// Acquire-load the kernel's SQ head so we know how much room is
	// in the ring. We require that the kernel has consumed every
	// previous batch before submitting a new one (since we always
	// wait for all CQEs); this means head == tail at this point.
	// Defensive check.
	head := loadAcquire(r.sqHead)
	tail := *r.sqTail
	if tail-head != 0 {
		return 0, fmt.Errorf("io_uring SQ not empty at SubmitStatxBatch entry: head=%d tail=%d", head, tail)
	}

	// Prepare each SQE and put its index into the SQ ring array.
	for i, req := range reqs {
		idx := (tail + uint32(i)) & r.sqMask
		sqe := r.sqeAt(idx)
		// io_uring_prep_statx (from liburing): opcode = IORING_OP_STATX,
		// fd = dirfd, off = (uint64)statxbuf, addr = (uint64)path,
		// len = mask, statx_flags = flags. Everything else zeroed.
		*sqe = IoUringSqe{
			Opcode:   IoringOpStatx,
			Fd:       req.Dirfd,
			Off:      uint64(uintptr(unsafe.Pointer(req.Out))),
			Addr:     uint64(uintptr(unsafe.Pointer(req.Path))),
			Len:      req.Mask,
			OpFlags:  uint32(req.Flags),
			UserData: req.UserData,
		}
		r.sqArray[idx] = idx
	}

	// Release-store the new SQ tail so the kernel sees our SQEs.
	storeRelease(r.sqTail, tail+uint32(len(reqs)))

	// Submit + wait in one syscall.
	r1, _, e1 := unix.Syscall6(
		unix.SYS_IO_URING_ENTER,
		uintptr(r.fd),
		uintptr(len(reqs)),            // to_submit
		uintptr(len(reqs)),            // min_complete
		uintptr(IoringEnterGetevents), // flags
		0,                             // sig (unused)
		0,                             // sigsz (unused)
	)
	if e1 != 0 {
		return 0, fmt.Errorf("io_uring_enter: %w", syscall.Errno(e1))
	}
	return int(r1), nil
}
