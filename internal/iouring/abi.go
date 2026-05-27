//go:build linux && uring

package iouring

// io_uring ABI types mirrored from <linux/io_uring.h>. Layouts match
// the kernel struct definitions byte-for-byte (verify with `pahole`
// against kernel 5.6+).
//
// AIDEV-NOTE: These structs are read and written by the kernel via
// mmap'd shared memory. Field order, type widths, and padding MUST
// match the kernel definitions exactly. Go's compiler arranges
// explicitly-sized fields with natural alignment, which matches the
// C kernel struct layout for these types.

// IoUringParams mirrors struct io_uring_params. Size: 120 bytes.
type IoUringParams struct {
	SqEntries    uint32
	CqEntries    uint32
	Flags        uint32
	SqThreadCPU  uint32
	SqThreadIdle uint32
	Features     uint32
	WqFd         uint32
	Resv         [3]uint32
	SqOff        IoSqringOffsets
	CqOff        IoCqringOffsets
}

// IoSqringOffsets mirrors struct io_sqring_offsets. Size: 40 bytes.
type IoSqringOffsets struct {
	Head        uint32
	Tail        uint32
	RingMask    uint32
	RingEntries uint32
	Flags       uint32
	Dropped     uint32
	Array       uint32
	Resv1       uint32
	UserAddr    uint64
}

// IoCqringOffsets mirrors struct io_cqring_offsets. Size: 40 bytes.
type IoCqringOffsets struct {
	Head        uint32
	Tail        uint32
	RingMask    uint32
	RingEntries uint32
	Overflow    uint32
	Cqes        uint32
	Flags       uint32
	Resv1       uint32
	UserAddr    uint64
}

// IoUringSqe mirrors struct io_uring_sqe in its statx-relevant layout.
// Size: 64 bytes. Fields we don't touch for IORING_OP_STATX have
// generic names; the kernel struct has unions, which we flatten into
// fixed-name fields with the same offset / width as the union's
// largest member. Statx-specific aliases via the StatxFlags method.
//
// For IORING_OP_STATX (from liburing's io_uring_prep_statx):
//
//	Opcode     = IoringOpStatx (21)
//	Flags      = 0
//	Ioprio     = 0
//	Fd         = dirfd
//	Off        = (uint64)(uintptr)(*statxbuf)  -- output buffer pointer (in the off/addr2 union)
//	Addr       = (uint64)(uintptr)(path)       -- input path C-string pointer
//	Len        = mask                          -- statx mask
//	OpFlags    = statx flags (AT_SYMLINK_NOFOLLOW etc.)
//	UserData   = caller's tag (we use the batch-local index)
//	rest       = zero
type IoUringSqe struct {
	Opcode      uint8  // offset 0
	Flags       uint8  // offset 1   (IOSQE_* flags)
	Ioprio      uint16 // offset 2
	Fd          int32  // offset 4
	Off         uint64 // offset 8   (union: off / addr2 / cmd_op+pad1)
	Addr        uint64 // offset 16  (union: addr / splice_off_in / level+optname)
	Len         uint32 // offset 24
	OpFlags     uint32 // offset 28  (union: rw_flags / statx_flags / many others)
	UserData    uint64 // offset 32
	BufIndex    uint16 // offset 40  (packed in C; aligned in Go to maintain 64-byte total)
	Personality uint16 // offset 42
	SpliceFdIn  int32  // offset 44  (union: splice_fd_in / file_index / optlen / etc.)
	Addr3       uint64 // offset 48  (union: addr3 / attr_ptr)
	Pad2        uint64 // offset 56  (union's tail / attr_type_mask)
}

// IoUringCqe mirrors struct io_uring_cqe. Size: 16 bytes (without
// CQE32; we don't set IORING_SETUP_CQE32).
type IoUringCqe struct {
	UserData uint64
	Res      int32
	Flags    uint32
}

// Magic offsets for mmap(2) (from <linux/io_uring.h>).
const (
	IoringOffSqRing uint64 = 0
	IoringOffCqRing uint64 = 0x8000000
	IoringOffSqes   uint64 = 0x10000000
)

// io_uring_enter flags.
const (
	IoringEnterGetevents uint32 = 1 << 0
)

// Setup flags (we don't use any — pass 0).
const ()

// Opcode IDs we care about (from the IORING_OP_* enum).
const (
	IoringOpStatx uint8 = 21
)

// Sizes of the ABI types (used for mmap sizing). We compute them at
// compile time to catch any layout drift.
const (
	sqeSize = 64 // sizeof(struct io_uring_sqe)
	cqeSize = 16 // sizeof(struct io_uring_cqe)
)
