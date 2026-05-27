//go:build linux && uring

package iouring

import (
	"errors"
	"fmt"
	"runtime"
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
// to submit them all and wait for all completions. Blocking.
//
// Preconditions (verified at entry):
//   - SQ MUST be empty (head == tail). Submitting into a non-empty
//     SQ would race with whatever the previous caller queued.
//   - CQ MUST be empty (head == tail). Otherwise the kernel could
//     satisfy our min_complete=len(reqs) wait with old (stale) CQEs
//     instead of waiting for the new ones, returning before the
//     kernel finishes writing to our pathBufs / statxOut buffers.
//
// Callers MUST drain the CQ via ReapCompletions before the next
// SubmitStatxBatch. The Phase 5 uring walker does this naturally
// (submit -> reap full batch -> submit next batch).
//
// MUST NOT be called concurrently on the same Ring.
//
// AIDEV-NOTE: Combines submit + wait into one io_uring_enter syscall
// (toSubmit = len(reqs), minComplete = len(reqs), flags =
// IORING_ENTER_GETEVENTS). The round-trip reduction is the main
// uring win. Blocking semantics make the buffer lifetime contract
// safe without runtime.Pinner — the kernel holds no async pointers
// into our memory after the syscall returns. EINTR is retried with
// toSubmit=0 (we already published the SQ tail) so a signal during
// the wait can't leave SQEs in flight while the caller releases the
// buffers. runtime.KeepAlive(reqs) anchors the caller's typed
// pointers (Path / Out / Statx_t) so the GC sees them as live for
// the full kernel-side duration — the uintptr conversions used to
// pack pointer values into the SQE bytes are otherwise invisible to
// Go's escape analysis.
//
// Returns nil on success; the actual SQE-submitted count from the
// kernel is not exposed (it's always len(reqs) on success after
// EINTR retry; the CQE-completion count is what callers care about
// and is observed via ReapCompletions).
func (r *Ring) SubmitStatxBatch(reqs []StatxRequest) error {
	if len(reqs) == 0 {
		return nil
	}
	if uint32(len(reqs)) > r.params.SqEntries {
		return fmt.Errorf("statx batch of %d exceeds ring depth %d", len(reqs), r.params.SqEntries)
	}

	// Acquire-load the kernel's SQ head so we know how much room is
	// in the ring. Defensive check: SQ must be empty.
	sqHead := loadAcquire(r.sqHead)
	sqTail := *r.sqTail
	if sqTail-sqHead != 0 {
		return fmt.Errorf("io_uring SQ not empty at SubmitStatxBatch entry: head=%d tail=%d", sqHead, sqTail)
	}
	// CQ must also be empty — stale CQEs would satisfy our wait early.
	cqHead := *r.cqHead
	cqTail := loadAcquire(r.cqTail)
	if cqTail-cqHead != 0 {
		return fmt.Errorf("io_uring CQ not drained at SubmitStatxBatch entry: head=%d tail=%d; call ReapCompletions first", cqHead, cqTail)
	}

	// Prepare each SQE and put its index into the SQ ring array.
	for i, req := range reqs {
		idx := (sqTail + uint32(i)) & r.sqMask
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
	storeRelease(r.sqTail, sqTail+uint32(len(reqs)))

	// Submit + wait. On EINTR retry with toSubmit=0 (we already
	// published the SQ tail; the kernel knows about the SQEs). The
	// retry waits until min_complete CQEs are visible OR another
	// signal interrupts. Loop until success or non-EINTR error.
	toSubmit := uintptr(len(reqs))
	for {
		r1, _, e1 := unix.Syscall6(
			unix.SYS_IO_URING_ENTER,
			uintptr(r.fd),
			toSubmit,
			uintptr(len(reqs)),            // min_complete
			uintptr(IoringEnterGetevents), // flags
			0,                             // sig (unused)
			0,                             // sigsz (unused)
		)
		_ = r1
		if e1 == 0 {
			break // kernel guarantees min_complete CQEs are now visible
		}
		if errors.Is(syscall.Errno(e1), syscall.EINTR) {
			// SQEs are already published — don't re-submit on retry.
			toSubmit = 0
			continue
		}
		// Non-EINTR error: the ring is in an unknown state. We
		// can't safely release the caller's buffers (the kernel
		// might still be writing to them). The cleanest action is
		// to surface the error and let the caller Close the ring,
		// which munmaps the rings and revokes the kernel's access.
		// The walker treats this as a root-fatal error.
		runtime.KeepAlive(reqs)
		return fmt.Errorf("io_uring_enter: %w", syscall.Errno(e1))
	}

	// Anchor the caller's StatxRequest slice (which owns refs to
	// Path / Out) so the GC sees those pointers as live for the
	// entire kernel-side duration. Without this, the uintptr
	// conversions above are invisible to escape analysis and the
	// GC could free the backing storage during the syscall.
	runtime.KeepAlive(reqs)
	return nil
}
