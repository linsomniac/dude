package stdlib

import (
	"context"
	"sync"

	"github.com/jafo/dude/internal/model"
)

// coordinator is the per-WalkRoot unbounded FIFO of DirJob values, paired
// with the cancellation watcher. Each WalkRoot call constructs a fresh
// coordinator (so two concurrent roots — Phase 1 doesn't run them
// concurrently, but the model permits it — are isolated).
//
// AIDEV-NOTE: Cancellation invariant — Push is non-blocking (queue is
// unbounded); Pop blocks until a job is available, the queue is closed, or
// the watcher sets `cancelled = true`. Workers MUST also select on
// walkCtx.Done() when sending to the sink so a stalled reducer doesn't lock
// us into ignoring cancellation between Pop and the next Push. AddInFlight
// MUST precede Push, so the coordinator never observes inflight == 0 while a
// child is still in transit between workers.
type coordinator struct {
	mu        sync.Mutex
	cond      *sync.Cond
	q         []model.DirJob
	inflight  int64
	cancelled bool
	closed    bool

	// rootErrMu guards rootErr — set by the walker when a depth-0 job fails
	// fatally (open/readdir EACCES/ENOENT/Other on a root) so WalkRoot can
	// return the error back to the CLI per SPEC § 6.2 step 1 / 5b root-abort.
	rootErrMu sync.Mutex
	rootErr   error
}

// newCoordinator wires the cancel watcher to walkCtx. The watcher exits on
// either external cancellation (walkCtx.Done()) or normal completion
// (WalkRoot's deferred walkCancel()). _workers is accepted but not stored —
// it's part of the contract documented by the SPEC (§ 6.2) so the call site
// reads naturally; worker scheduling is the WalkRoot caller's responsibility.
func newCoordinator(walkCtx context.Context, _workers int) *coordinator {
	c := &coordinator{}
	c.cond = sync.NewCond(&c.mu)

	go func() {
		<-walkCtx.Done()
		c.mu.Lock()
		c.cancelled = true
		c.cond.Broadcast()
		c.mu.Unlock()
	}()

	return c
}

// AddInFlight increments the in-flight counter by n. Must be called BEFORE
// Push (SPEC § 6.2): so long as inflight is incremented before children
// become reachable in the queue, the coordinator never observes inflight ==
// 0 with work pending.
func (c *coordinator) AddInFlight(n int64) {
	c.mu.Lock()
	c.inflight += n
	c.mu.Unlock()
}

// Push appends a job to the queue. Non-blocking (queue is unbounded). The
// caller must have already AddInFlight'd for this job.
func (c *coordinator) Push(j model.DirJob) {
	c.mu.Lock()
	c.q = append(c.q, j)
	c.cond.Signal()
	c.mu.Unlock()
}

// Pop blocks until a job is available, the queue is closed (inflight reached
// 0 with no work remaining), or cancellation fires. Returns (job, true) on
// success; (zero, false) on close or cancel.
func (c *coordinator) Pop() (model.DirJob, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		if c.cancelled {
			return model.DirJob{}, false
		}
		if len(c.q) > 0 {
			j := c.q[0]
			c.q = c.q[1:]
			return j, true
		}
		if c.closed {
			return model.DirJob{}, false
		}
		c.cond.Wait()
	}
}

// Done is called by a worker after it finishes processing a job (including
// emitting the final DirBatch and pushing any subdir jobs). Decrements
// inflight and, if it hits 0 with cancellation not set, closes the queue so
// the remaining blocked workers exit Pop with (zero, false).
func (c *coordinator) Done() {
	c.mu.Lock()
	c.inflight--
	if c.inflight == 0 && !c.cancelled {
		c.closed = true
		c.cond.Broadcast()
	}
	c.mu.Unlock()
}

// SetRootError records a fatal error from a depth-0 job. WalkRoot reads this
// via RootError() after all workers exit and returns it to the CLI (SPEC
// § 6.2 step 1 / 5b root-abort, § 3.5). First-write wins — if two root jobs
// somehow race (shouldn't happen; only one root job per WalkRoot), the
// earlier error is preserved.
func (c *coordinator) SetRootError(err error) {
	c.rootErrMu.Lock()
	if c.rootErr == nil {
		c.rootErr = err
	}
	c.rootErrMu.Unlock()
}

// RootError returns any error recorded by SetRootError; nil otherwise.
func (c *coordinator) RootError() error {
	c.rootErrMu.Lock()
	defer c.rootErrMu.Unlock()
	return c.rootErr
}

// inFlight returns the current in-flight count. Test-only.
func (c *coordinator) inFlight() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inflight
}

// queueLen returns the current queue length. Test-only.
func (c *coordinator) queueLen() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.q)
}

// isCancelled reports whether the watcher has set the cancel flag. Test-only.
func (c *coordinator) isCancelled() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cancelled
}

// isClosed reports whether quiescence-driven close has fired. Test-only.
func (c *coordinator) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// snapshot returns (queueLen, inflight) under a single lock acquisition so
// the invariant `queueLen <= inflight` can be sampled atomically. Test-only.
func (c *coordinator) snapshot() (int, int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.q), c.inflight
}
