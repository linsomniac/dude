//go:build linux && uring

package iouring

import (
	"fmt"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// StatxBatchSize is the maximum number of IORING_OP_STATX SQEs the
// walker submits in one io_uring_enter round-trip. 256 is the
// canonical Phase 5 value (PHASE_5.md § 4.4):
//
//   - Linux io_uring ring queue depth must be a power of two; 256 is
//     the smallest power of two that meaningfully amortizes the
//     io_uring_enter syscall cost.
//   - Most directories have fanout < 256 (typical filesystem layouts
//     skew small); one batch == one directory's worth of entries in
//     the common case.
//   - Larger batches (1024+) bloat per-worker memory without
//     proportional speedup — kernel saturates at ~256 in-flight statx
//     ops per ring on typical hardware.
//
// AIDEV-NOTE: This is also the ring queue depth (SQ size == CQ size
// == 256). For directories with > 256 entries the walker submits
// multiple batches per dir.
const StatxBatchSize = 256

// Ring is a per-worker io_uring instance.
//
// AIDEV-NOTE: NOT safe for concurrent use. Each worker owns one Ring
// for the worker's lifetime. Sharing across workers would require
// mutexing every SubmitStatxBatch / ReapCompletions call, defeating
// the batching win.
type Ring struct {
	fd     int
	sqRing []byte
	cqRing []byte
	sqes   []byte
	params IoUringParams

	// Cached pointers/values derived from params + the mmap'd ring
	// memory. Computed once in New() so the hot paths don't re-derive.
	sqHead    *uint32 // SQ ring head (kernel reads)
	sqTail    *uint32 // SQ ring tail (we write)
	sqMask    uint32  // SqEntries - 1
	sqArray   []uint32
	sqeBase   unsafe.Pointer // &sqes[0]
	cqHead    *uint32        // CQ ring head (we read+write)
	cqTail    *uint32        // CQ ring tail (kernel writes)
	cqMask    uint32         // CqEntries - 1
	cqEntries uint32
	cqeBase   unsafe.Pointer // &cqRing[cq_off.cqes]
	closed    bool
}

// New creates a Ring with the given queue depth. `depth` MUST be a
// power of two; StatxBatchSize is the canonical value.
//
// Returns ENOSYS on a kernel without io_uring (pre-5.1) and EPERM on
// a kernel where io_uring_setup is blocked by seccomp / capability
// filters.
//
// AIDEV-NOTE: The Ring takes ownership of the io_uring fd. The fd is
// closed by Close(); the SQ/CQ ring mmaps and the SQE mmap are
// munmapped by Close(). Lifecycle is per-worker; a Ring leaked
// through a missing Close() will leak a kernel-side ring too.
func New(depth uint32) (*Ring, error) {
	if depth == 0 || depth&(depth-1) != 0 {
		return nil, fmt.Errorf("io_uring ring depth must be a non-zero power of two, got %d", depth)
	}

	var params IoUringParams
	// x/sys v0.45.0 doesn't export an IoUringSetup wrapper — go
	// through the raw syscall.
	r1, _, e1 := unix.Syscall6(unix.SYS_IO_URING_SETUP, uintptr(depth), uintptr(unsafe.Pointer(&params)), 0, 0, 0, 0)
	if e1 != 0 {
		return nil, fmt.Errorf("io_uring_setup(%d): %w", depth, syscall.Errno(e1))
	}
	fd := int(r1)

	ring := &Ring{fd: fd, params: params}
	if err := ring.mmapAll(); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	ring.deriveOffsets()
	return ring, nil
}

func (r *Ring) mmapAll() error {
	// SQ ring size: sq_off.array + sq_entries * sizeof(uint32).
	sqRingSize := int(r.params.SqOff.Array) + int(r.params.SqEntries)*4
	cqRingSize := int(r.params.CqOff.Cqes) + int(r.params.CqEntries)*cqeSize
	sqesSize := int(r.params.SqEntries) * sqeSize

	flags := unix.MAP_SHARED | unix.MAP_POPULATE

	sqRing, err := unix.Mmap(r.fd, int64(IoringOffSqRing), sqRingSize, unix.PROT_READ|unix.PROT_WRITE, flags)
	if err != nil {
		return fmt.Errorf("mmap SQ ring: %w", err)
	}
	r.sqRing = sqRing

	cqRing, err := unix.Mmap(r.fd, int64(IoringOffCqRing), cqRingSize, unix.PROT_READ|unix.PROT_WRITE, flags)
	if err != nil {
		_ = unix.Munmap(r.sqRing)
		r.sqRing = nil
		return fmt.Errorf("mmap CQ ring: %w", err)
	}
	r.cqRing = cqRing

	sqes, err := unix.Mmap(r.fd, int64(IoringOffSqes), sqesSize, unix.PROT_READ|unix.PROT_WRITE, flags)
	if err != nil {
		_ = unix.Munmap(r.sqRing)
		_ = unix.Munmap(r.cqRing)
		r.sqRing = nil
		r.cqRing = nil
		return fmt.Errorf("mmap SQEs: %w", err)
	}
	r.sqes = sqes
	return nil
}

// deriveOffsets caches the pointers + masks we'll re-read on the hot
// path.
func (r *Ring) deriveOffsets() {
	sqRingBase := unsafe.Pointer(&r.sqRing[0])
	cqRingBase := unsafe.Pointer(&r.cqRing[0])

	r.sqHead = (*uint32)(unsafe.Pointer(uintptr(sqRingBase) + uintptr(r.params.SqOff.Head)))
	r.sqTail = (*uint32)(unsafe.Pointer(uintptr(sqRingBase) + uintptr(r.params.SqOff.Tail)))
	maskPtr := (*uint32)(unsafe.Pointer(uintptr(sqRingBase) + uintptr(r.params.SqOff.RingMask)))
	r.sqMask = *maskPtr

	// sqArray is an array of params.SqEntries uint32 indices into the
	// SQE array. We index it directly via slice-header surgery.
	r.sqArray = unsafe.Slice(
		(*uint32)(unsafe.Pointer(uintptr(sqRingBase)+uintptr(r.params.SqOff.Array))),
		r.params.SqEntries,
	)

	r.sqeBase = unsafe.Pointer(&r.sqes[0])

	r.cqHead = (*uint32)(unsafe.Pointer(uintptr(cqRingBase) + uintptr(r.params.CqOff.Head)))
	r.cqTail = (*uint32)(unsafe.Pointer(uintptr(cqRingBase) + uintptr(r.params.CqOff.Tail)))
	cqMaskPtr := (*uint32)(unsafe.Pointer(uintptr(cqRingBase) + uintptr(r.params.CqOff.RingMask)))
	r.cqMask = *cqMaskPtr
	r.cqEntries = r.params.CqEntries
	r.cqeBase = unsafe.Pointer(uintptr(cqRingBase) + uintptr(r.params.CqOff.Cqes))
}

// Close unmaps the rings and closes the io_uring fd. Idempotent;
// calling Close on an already-closed Ring is a no-op.
func (r *Ring) Close() error {
	if r == nil || r.closed {
		return nil
	}
	r.closed = true
	var firstErr error
	if r.sqes != nil {
		if err := unix.Munmap(r.sqes); err != nil && firstErr == nil {
			firstErr = err
		}
		r.sqes = nil
	}
	if r.cqRing != nil {
		if err := unix.Munmap(r.cqRing); err != nil && firstErr == nil {
			firstErr = err
		}
		r.cqRing = nil
	}
	if r.sqRing != nil {
		if err := unix.Munmap(r.sqRing); err != nil && firstErr == nil {
			firstErr = err
		}
		r.sqRing = nil
	}
	if r.fd >= 0 {
		if err := unix.Close(r.fd); err != nil && firstErr == nil {
			firstErr = err
		}
		r.fd = -1
	}
	return firstErr
}

// sqeAt returns a pointer to the SQE at the given index in the SQE
// array (NOT the SQ-ring array of indices). Used by SubmitStatxBatch
// for direct field writes.
func (r *Ring) sqeAt(idx uint32) *IoUringSqe {
	return (*IoUringSqe)(unsafe.Pointer(uintptr(r.sqeBase) + uintptr(idx)*uintptr(sqeSize)))
}

// cqeAt returns a pointer to the CQE at the given index in the CQ
// array.
func (r *Ring) cqeAt(idx uint32) *IoUringCqe {
	return (*IoUringCqe)(unsafe.Pointer(uintptr(r.cqeBase) + uintptr(idx)*uintptr(cqeSize)))
}

// loadAcquire reads *p with acquire semantics. Pairs with the
// kernel's release-store on the same field. We use the runtime's
// atomic primitives which on x86 are plain MOVs (the architecture
// already implements release/acquire) and on arm64/ppc64/s390x
// generate the proper barriers.
func loadAcquire(p *uint32) uint32 {
	return atomic.LoadUint32(p)
}

// storeRelease writes v to *p with release semantics. Pairs with the
// kernel's acquire-load on the same field.
func storeRelease(p *uint32, v uint32) {
	atomic.StoreUint32(p, v)
}
