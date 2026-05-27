package stdlib

import (
	"context"
	"errors"
	"math/rand"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/jafo/dude/internal/model"
)

// TestCoordinatorEmptyQuiescence: a coordinator with no work added closes
// itself out via Done() and Pop returns (_, false) without blocking forever.
func TestCoordinatorEmptyQuiescence(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	coord := newCoordinator(ctx, 4)
	coord.AddInFlight(1)
	// Simulate immediate completion of the lone "root" job: emit nothing,
	// no children pushed.
	coord.Done()

	// Pop must now drain to (false).
	if _, ok := coord.Pop(); ok {
		t.Fatal("Pop returned ok=true on closed empty queue")
	}
	if !coord.isClosed() {
		t.Fatal("queue should be closed after Done dropped inflight to 0")
	}
}

// TestCoordinatorSingleJob: one job in / one job out.
func TestCoordinatorSingleJob(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	coord := newCoordinator(ctx, 1)
	want := model.DirJob{Path: "/x", RootIdx: 0}
	coord.AddInFlight(1)
	coord.Push(want)

	got, ok := coord.Pop()
	if !ok {
		t.Fatal("Pop returned ok=false on a job that was Push'd")
	}
	if got.Path != want.Path {
		t.Fatalf("Pop returned %+v; want %+v", got, want)
	}
	coord.Done()

	// Queue should now be closed.
	if _, ok := coord.Pop(); ok {
		t.Fatal("Pop returned ok=true after queue drained")
	}
}

// TestCoordinatorRandomizedSchedule simulates a randomized produce/consume
// pattern that mirrors the walker: each "processed" job may push between 0
// and 4 children. The coordinator must terminate (no deadlock), and all
// pushed jobs must be popped exactly once.
func TestCoordinatorRandomizedSchedule(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const (
		nWorkers = 8
		seed     = 42
	)

	r := rand.New(rand.NewSource(seed)) //nolint:gosec // deterministic test seed
	rmu := sync.Mutex{}

	coord := newCoordinator(ctx, nWorkers)

	var (
		pushed atomic.Int64
		popped atomic.Int64
		spawn  atomic.Int64
	)

	// Initial seed: one root job, plus a deterministic budget so the test
	// terminates.
	coord.AddInFlight(1)
	coord.Push(model.DirJob{Path: "/root"})
	pushed.Add(1)

	// Budget of total spawns to keep the test bounded.
	const spawnBudget = 256

	var wg sync.WaitGroup
	for i := 0; i < nWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				_, ok := coord.Pop()
				if !ok {
					return
				}
				popped.Add(1)

				// Decide how many children to push, with budget.
				rmu.Lock()
				k := r.Intn(5) // 0..4
				rmu.Unlock()
				for j := 0; j < k; j++ {
					if spawn.Add(1) > spawnBudget {
						break
					}
					coord.AddInFlight(1)
					coord.Push(model.DirJob{Path: "/child"})
					pushed.Add(1)
				}
				coord.Done()
			}
		}()
	}

	// Wait for workers to drain. The coordinator should naturally close
	// itself when inflight hits 0.
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("workers did not drain in 5s; pushed=%d popped=%d inflight=%d closed=%v",
			pushed.Load(), popped.Load(), coord.inFlight(), coord.isClosed())
	}

	if got, want := popped.Load(), pushed.Load(); got != want {
		t.Fatalf("popped=%d want pushed=%d", got, want)
	}
	if !coord.isClosed() {
		t.Fatalf("queue should be closed after natural quiescence")
	}
	if got := coord.inFlight(); got != 0 {
		t.Fatalf("inflight should be 0 after quiescence; got %d", got)
	}
}

// TestCoordinatorCancelMidPush: cancel context with work outstanding;
// workers see cancelled=true and Pop returns false, then WalkRoot
// equivalent exits cleanly.
func TestCoordinatorCancelMidPush(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx, cancel := context.WithCancel(context.Background())

	coord := newCoordinator(ctx, 4)
	coord.AddInFlight(100)
	for i := 0; i < 100; i++ {
		coord.Push(model.DirJob{Path: "/q"})
	}

	// Cancel and ensure workers exit.
	cancel()

	deadline := time.After(2 * time.Second)
	for !coord.isCancelled() {
		select {
		case <-deadline:
			t.Fatal("watcher did not set cancelled=true in 2s")
		default:
			runtime.Gosched()
		}
	}

	// All Pop calls now return (false).
	for i := 0; i < 10; i++ {
		if _, ok := coord.Pop(); ok {
			t.Fatal("Pop returned ok=true after cancel")
		}
	}
}

// TestCoordinatorWatcherReapsOnCleanReturn locks in the SPEC § 6.2 fix: the
// watcher listens on walkCtx (a child of ctx), so a `defer walkCancel()` at
// the end of a clean WalkRoot reaps the watcher with no goroutine leak.
// goleak.VerifyNone catches a regression here.
func TestCoordinatorWatcherReapsOnCleanReturn(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background() // caller's ctx — never cancelled

	// Simulate WalkRoot: derive walkCtx, build coordinator, do trivial
	// work, defer walkCancel.
	func() {
		walkCtx, walkCancel := context.WithCancel(ctx)
		defer walkCancel()

		coord := newCoordinator(walkCtx, 1)
		coord.AddInFlight(1)
		coord.Push(model.DirJob{Path: "/r"})
		if _, ok := coord.Pop(); !ok {
			t.Fatal("Pop returned ok=false unexpectedly")
		}
		coord.Done()
		if _, ok := coord.Pop(); ok {
			t.Fatal("Pop returned ok=true after drain")
		}
	}()
	// Give the watcher a moment to actually exit on walkCancel firing.
	time.Sleep(50 * time.Millisecond)
}

// TestCoordinatorFullSinkCancelBoundedDrain verifies the PHASE_1.md § 4.4
// sink-send protocol: workers using `select { case sink <- batch:
// case <-walkCtx.Done(): }` MUST drain in bounded time when ctx is
// cancelled, even if the sink is full / has no reader. Without the
// walkCtx.Done() branch a worker would block forever on a stalled-reducer
// sink even after the coordinator's watcher sets cancelled = true.
//
// AIDEV-NOTE: This is a coordinator-test-file test for a walker-side
// invariant per PHASE_1.md § 4.4. The fake workers below mirror the real
// walker's sink-send select pattern so a regression in either the
// coordinator's watcher OR the walker's send protocol surfaces here.
func TestCoordinatorFullSinkCancelBoundedDrain(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx, cancel := context.WithCancel(context.Background())

	walkCtx, walkCancel := context.WithCancel(ctx)
	defer walkCancel()

	coord := newCoordinator(walkCtx, 4)

	const nJobs = 16
	coord.AddInFlight(nJobs)
	for i := 0; i < nJobs; i++ {
		coord.Push(model.DirJob{Path: "/x"})
	}

	// Unbuffered, never-read sink — every fake-worker send blocks.
	sink := make(chan model.ReducerInput)

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				_, ok := coord.Pop()
				if !ok {
					return
				}
				// The PHASE_1.md § 4.4 select pattern: never block
				// unconditionally on the sink.
				select {
				case sink <- model.DirBatch{}:
					// delivered (won't happen here — no reader).
				case <-walkCtx.Done():
					// cancellation honored; worker exits cooperatively.
					return
				}
				coord.Done()
			}
		}()
	}

	// Give workers a moment to stall on the full sink.
	time.Sleep(50 * time.Millisecond)

	// Cancel and demand bounded drain.
	cancel()

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("workers did not drain within 2s after cancel; inflight=%d cancelled=%v",
			coord.inFlight(), coord.isCancelled())
	}
}

// TestCoordinatorRootError: SetRootError stashes the first error; RootError
// returns it; subsequent SetRootError calls don't overwrite.
func TestCoordinatorRootError(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	coord := newCoordinator(ctx, 1)
	if err := coord.RootError(); err != nil {
		t.Fatalf("RootError on fresh coord = %v; want nil", err)
	}
	e1 := errors.New("first")
	e2 := errors.New("second")
	coord.SetRootError(e1)
	coord.SetRootError(e2)
	if got := coord.RootError(); !errors.Is(got, e1) {
		t.Fatalf("RootError = %v; want first error %v", got, e1)
	}
}

// TestCoordinatorInFlightInvariantUnderLoad asserts that inflight monotonely
// decreases to 0 only after every job pushed has been popped + Done'd. We
// sample periodically and verify queueLen+inflight is always consistent.
func TestCoordinatorInFlightInvariantUnderLoad(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	coord := newCoordinator(ctx, 4)

	const N = 5000
	coord.AddInFlight(N)
	for i := 0; i < N; i++ {
		coord.Push(model.DirJob{Path: "/x"})
	}

	// Sampling goroutine to check invariant inflight >= queueLen.
	var sampleErr atomic.Value
	stopSample := make(chan struct{})
	go func() {
		for {
			select {
			case <-stopSample:
				return
			default:
				q, f := coord.snapshot()
				if int64(q) > f {
					sampleErr.Store(struct {
						q int64
						f int64
					}{int64(q), f})
					return
				}
				runtime.Gosched()
			}
		}
	}()

	// Workers drain.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				_, ok := coord.Pop()
				if !ok {
					return
				}
				coord.Done()
			}
		}()
	}
	wg.Wait()
	close(stopSample)

	if v := sampleErr.Load(); v != nil {
		t.Fatalf("invariant violated: queueLen > inflight at some point: %+v", v)
	}
	if got := coord.inFlight(); got != 0 {
		t.Fatalf("inflight = %d; want 0", got)
	}
}
