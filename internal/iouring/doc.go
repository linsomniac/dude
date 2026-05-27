//go:build linux && uring

// Package iouring is a minimal Go wrapper around the Linux io_uring
// syscalls. It exposes only what the Phase 5 uring walker needs:
// per-worker Ring lifecycle (New, Close) and batched IORING_OP_STATX
// submission + completion reaping.
//
// AIDEV-NOTE: This package is intentionally narrow. It does NOT
// expose general SQE preparation, fixed files, polling mode,
// multi-shot ops, or any operation other than IORING_OP_STATX.
// Widening the surface is out of scope for Phase 5 — see PHASE_5.md
// § 7. If a future phase needs broader io_uring usage (e.g.
// IORING_OP_OPENAT batching, or IORING_OP_GETDENTS), the right move
// is a follow-up package design, not piecemeal expansion here.
//
// AIDEV-NOTE: x/sys v0.45.0 only exports the io_uring SYSCALL NUMBERS
// (SYS_IO_URING_SETUP, SYS_IO_URING_ENTER). The ABI structs
// (IoUringParams, IoUringSqe, IoUringCqe, IoSqringOffsets,
// IoCqringOffsets) and the opcode/flag/offset constants are mirrored
// HERE from <linux/io_uring.h> (kernel 5.6 baseline, stable since
// kernel 5.4). We invoke the syscalls via unix.Syscall6.
package iouring
