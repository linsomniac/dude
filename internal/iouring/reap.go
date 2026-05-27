//go:build linux && uring

package iouring

// CQE is one io_uring completion entry, decoded from the CQ array.
type CQE struct {
	UserData uint64
	Res      int32  // negative errno on failure; 0 on success
	Flags    uint32 // IORING_CQE_F_* (unused for IORING_OP_STATX)
}

// ReapCompletions walks the CQ ring, yielding each completed CQE to
// the callback. Stops when the ring is drained OR when the callback
// returns false. Returns the number of CQEs yielded.
//
// MUST NOT be called concurrently on the same Ring.
//
// AIDEV-NOTE: The walker calls ReapCompletions immediately after
// SubmitStatxBatch (in the same workerLoop iteration). The CQE order
// is NOT the SQE submission order — the kernel may complete statx
// requests in any order. The walker matches CQEs to dirents via the
// UserData field (the batch-local index).
//
// CQ-head advance happens AFTER the callback returns true, so a
// callback that returns false leaves the unconsumed CQE in the ring
// for a subsequent ReapCompletions call. (Phase 5's uring walker
// doesn't use this — it always processes the full batch — but the
// API allows future callers to interleave reaping with cancellation
// checks.)
func (r *Ring) ReapCompletions(yield func(CQE) bool) int {
	head := *r.cqHead
	tail := loadAcquire(r.cqTail)
	var count int
	for head != tail {
		idx := head & r.cqMask
		raw := r.cqeAt(idx)
		cqe := CQE{
			UserData: raw.UserData,
			Res:      raw.Res,
			Flags:    raw.Flags,
		}
		if !yield(cqe) {
			// Caller stopped. Don't advance head past this CQE.
			break
		}
		head++
		count++
	}
	// Release-store the new CQ head so the kernel knows we've
	// consumed the CQEs.
	storeRelease(r.cqHead, head)
	return count
}
