//go:build linux && uring

package iouring

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// TestABILayout asserts the sizes of the mirrored io_uring ABI
// structs match the kernel ABI. If a future Go release changes the
// struct layout (e.g. padding rules), this test fails fast.
func TestABILayout(t *testing.T) {
	if got := unsafe.Sizeof(IoUringSqe{}); got != 64 {
		t.Errorf("sizeof(IoUringSqe) = %d; want 64", got)
	}
	if got := unsafe.Sizeof(IoUringCqe{}); got != 16 {
		t.Errorf("sizeof(IoUringCqe) = %d; want 16", got)
	}
	if got := unsafe.Sizeof(IoSqringOffsets{}); got != 40 {
		t.Errorf("sizeof(IoSqringOffsets) = %d; want 40", got)
	}
	if got := unsafe.Sizeof(IoCqringOffsets{}); got != 40 {
		t.Errorf("sizeof(IoCqringOffsets) = %d; want 40", got)
	}
	if got := unsafe.Sizeof(IoUringParams{}); got != 120 {
		t.Errorf("sizeof(IoUringParams) = %d; want 120", got)
	}
}

// TestRingLifecycle: New(256) succeeds, Close() releases everything.
func TestRingLifecycle(t *testing.T) {
	r, err := New(StatxBatchSize)
	if err != nil {
		// Probe may legitimately fail under seccomp; this is a CI
		// environment hazard. Skip when ENOSYS/EPERM.
		if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) {
			t.Skipf("io_uring unavailable on this host: %v", err)
		}
		t.Fatalf("New: %v", err)
	}
	if r.fd < 0 {
		t.Fatal("Ring.fd not set")
	}
	if err := r.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Idempotent.
	if err := r.Close(); err != nil {
		t.Fatalf("Close (2nd call): %v", err)
	}
}

// TestRingInvalidDepth: New() rejects zero and non-power-of-two depths.
func TestRingInvalidDepth(t *testing.T) {
	cases := []uint32{0, 3, 5, 7, 100, 1023}
	for _, d := range cases {
		if _, err := New(d); err == nil {
			t.Errorf("New(%d): want error", d)
		}
	}
}

// TestProbeAvailable: Probe() returns true on a CI runner. Skipped if
// io_uring is policy-blocked.
func TestProbeAvailable(t *testing.T) {
	// Quick availability check.
	r, err := New(2)
	if err != nil {
		if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) {
			t.Skipf("io_uring unavailable: %v", err)
		}
		t.Fatalf("New(2): %v", err)
	}
	_ = r.Close()

	if !Probe() {
		t.Fatal("Probe returned false on a runner that has io_uring (setup works)")
	}
}

// TestStatxBatchHappyPath: open a tmpdir with 10 files, submit a
// batch of 10 statx SQEs against them, reap completions, assert all
// 10 succeeded with populated Out fields.
func TestStatxBatchHappyPath(t *testing.T) {
	r, err := New(StatxBatchSize)
	if err != nil {
		if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) {
			t.Skipf("io_uring unavailable: %v", err)
		}
		t.Fatalf("New: %v", err)
	}
	defer r.Close()

	dir := t.TempDir()
	var names []string
	for i := 0; i < 10; i++ {
		name := "f" + string(rune('0'+i))
		names = append(names, name)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}

	dirfd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Open dir: %v", err)
	}
	defer unix.Close(dirfd)

	// Pin path bytes and statx output buffers in stable backing
	// memory (heap-allocated via make to force escape).
	pathBufs := make([][32]byte, 10)
	outBufs := make([]unix.Statx_t, 10)
	reqs := make([]StatxRequest, 10)
	for i, name := range names {
		n := copy(pathBufs[i][:31], name)
		pathBufs[i][n] = 0
		reqs[i] = StatxRequest{
			Dirfd:    int32(dirfd),
			Path:     &pathBufs[i][0],
			Flags:    unix.AT_STATX_SYNC_AS_STAT | unix.AT_SYMLINK_NOFOLLOW,
			Mask:     unix.STATX_BASIC_STATS,
			Out:      &outBufs[i],
			UserData: uint64(i),
		}
	}

	if err := r.SubmitStatxBatch(reqs); err != nil {
		t.Fatalf("SubmitStatxBatch: %v", err)
	}

	seen := make(map[uint64]CQE, 10)
	r.ReapCompletions(func(c CQE) bool {
		seen[c.UserData] = c
		return true
	})
	if len(seen) != 10 {
		t.Fatalf("reaped %d CQEs; want 10", len(seen))
	}
	for i, name := range names {
		c, ok := seen[uint64(i)]
		if !ok {
			t.Errorf("missing CQE for index %d (%s)", i, name)
			continue
		}
		if c.Res != 0 {
			t.Errorf("CQE[%d] (%s) Res = %d; want 0", i, name, c.Res)
			continue
		}
		out := &outBufs[i]
		if out.Size != 1 {
			t.Errorf("CQE[%d] (%s) Size = %d; want 1", i, name, out.Size)
		}
	}
}

// TestStatxBatchSubmitIsBlocking: SubmitStatxBatch must wait for all
// CQEs (not return early). Asserts that after the call returns, the
// expected number of CQEs are already in the ring without a second
// io_uring_enter.
func TestStatxBatchSubmitIsBlocking(t *testing.T) {
	r, err := New(StatxBatchSize)
	if err != nil {
		if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) {
			t.Skipf("io_uring unavailable: %v", err)
		}
		t.Fatalf("New: %v", err)
	}
	defer r.Close()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a"), []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	dirfd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer unix.Close(dirfd)

	pathBuf := [...]byte{'a', 0}
	var out unix.Statx_t
	req := StatxRequest{
		Dirfd:    int32(dirfd),
		Path:     &pathBuf[0],
		Flags:    unix.AT_STATX_SYNC_AS_STAT | unix.AT_SYMLINK_NOFOLLOW,
		Mask:     unix.STATX_BASIC_STATS,
		Out:      &out,
		UserData: 42,
	}

	start := time.Now()
	if err := r.SubmitStatxBatch([]StatxRequest{req}); err != nil {
		t.Fatalf("SubmitStatxBatch: %v", err)
	}
	elapsed := time.Since(start)
	_ = elapsed // We don't assert an upper bound — the kernel can be fast — only that the call returned.

	// CQE must already be in the ring (we don't call io_uring_enter again).
	tail := loadAcquire(r.cqTail)
	head := *r.cqHead
	if tail-head < 1 {
		t.Fatalf("CQE not in ring: tail=%d head=%d; want at least 1 unconsumed", tail, head)
	}
	var seen CQE
	r.ReapCompletions(func(c CQE) bool {
		seen = c
		return true // drain
	})
	if seen.UserData != 42 || seen.Res != 0 {
		t.Fatalf("seen = %+v; want UserData=42, Res=0", seen)
	}
}

// TestStatxBatchRequiresCqDrain: submitting a second batch without
// reaping CQEs from the first batch must fail with a descriptive
// error (otherwise the kernel could satisfy the new wait with stale
// CQEs). Phase 5 M2 codex finding #2.
func TestStatxBatchRequiresCqDrain(t *testing.T) {
	r, err := New(StatxBatchSize)
	if err != nil {
		if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) {
			t.Skipf("io_uring unavailable: %v", err)
		}
		t.Fatalf("New: %v", err)
	}
	defer r.Close()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a"), []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	dirfd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer unix.Close(dirfd)

	pathBuf := [...]byte{'a', 0}
	var out unix.Statx_t
	req := StatxRequest{
		Dirfd:    int32(dirfd),
		Path:     &pathBuf[0],
		Flags:    unix.AT_STATX_SYNC_AS_STAT | unix.AT_SYMLINK_NOFOLLOW,
		Mask:     unix.STATX_BASIC_STATS,
		Out:      &out,
		UserData: 1,
	}
	if err := r.SubmitStatxBatch([]StatxRequest{req}); err != nil {
		t.Fatalf("first SubmitStatxBatch: %v", err)
	}
	// Do NOT drain the CQ. Submit again; expect an error.
	if err := r.SubmitStatxBatch([]StatxRequest{req}); err == nil {
		t.Fatal("second SubmitStatxBatch returned nil; want CQ-not-drained error")
	}
	// Cleanup: drain so the t.Cleanup'd Close doesn't race kernel
	// writes if the kernel hadn't quite finished (probably already
	// done by now).
	r.ReapCompletions(func(CQE) bool { return true })
}

// TestStatxBatchOnEnoent: submitting a statx for a nonexistent path
// produces a CQE with Res = -ENOENT (still a successful submission;
// the FAILURE is per-CQE).
func TestStatxBatchOnEnoent(t *testing.T) {
	r, err := New(StatxBatchSize)
	if err != nil {
		if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) {
			t.Skipf("io_uring unavailable: %v", err)
		}
		t.Fatalf("New: %v", err)
	}
	defer r.Close()

	dir := t.TempDir()
	dirfd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer unix.Close(dirfd)

	pathBuf := [...]byte{'n', 'o', 'p', 'e', 0}
	var out unix.Statx_t
	req := StatxRequest{
		Dirfd:    int32(dirfd),
		Path:     &pathBuf[0],
		Flags:    unix.AT_STATX_SYNC_AS_STAT | unix.AT_SYMLINK_NOFOLLOW,
		Mask:     unix.STATX_BASIC_STATS,
		Out:      &out,
		UserData: 7,
	}
	if err := r.SubmitStatxBatch([]StatxRequest{req}); err != nil {
		t.Fatalf("SubmitStatxBatch: %v", err)
	}
	var seen CQE
	r.ReapCompletions(func(c CQE) bool {
		seen = c
		return true // drain
	})
	wantRes := -int32(unix.ENOENT)
	if seen.Res != wantRes {
		t.Errorf("seen.Res = %d; want %d (-ENOENT)", seen.Res, wantRes)
	}
}
