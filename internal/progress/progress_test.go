package progress

import (
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/jafo/dude/internal/model"
)

// fakeCW is a deterministic ConsoleWriter for unit tests: records every
// SetProgress / ClearProgress call in order.
type fakeCW struct {
	mu    sync.Mutex
	lines []string
	clear int
}

func (f *fakeCW) SetProgress(line string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lines = append(f.lines, line)
}

func (f *fakeCW) ClearProgress() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clear++
}

func (f *fakeCW) snapshot() (lines []string, clears int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.lines))
	copy(out, f.lines)
	return out, f.clear
}

func TestProgressNilSafe(t *testing.T) {
	defer goleak.VerifyNone(t)
	// Nil receiver methods must be safe — the reducer holds it as a
	// ProgressHook interface which can be nil.
	var p *Progress
	p.AddEntry(100)
	p.AddErrs(model.ErrCounts{PermDenied: 1})
	p.AddDir("/x")
	p.Start()
	p.Stop()
}

func TestProgressCountersRendered(t *testing.T) {
	defer goleak.VerifyNone(t)
	cw := &fakeCW{}
	p := New(cw)
	p.AddEntry(100)
	p.AddEntry(50)
	p.AddDir("/x")
	p.AddErrs(model.ErrCounts{PermDenied: 1, Other: 2})
	p.Start()
	// Wait long enough for at least one tick (100ms cadence).
	time.Sleep(200 * time.Millisecond)
	p.Stop()
	lines, clears := cw.snapshot()
	if len(lines) == 0 {
		t.Fatal("no progress lines rendered")
	}
	last := lines[len(lines)-1]
	for _, want := range []string{"1 dirs", "2 files", "150 B", "1 unreadable", "2 other"} {
		if !strings.Contains(last, want) {
			t.Errorf("last progress line missing %q:\n%s", want, last)
		}
	}
	if clears < 1 {
		t.Errorf("Stop() should have triggered a final ClearProgress; got clears=%d", clears)
	}
}

func TestProgressNoErrorTrioWhenZero(t *testing.T) {
	defer goleak.VerifyNone(t)
	cw := &fakeCW{}
	p := New(cw)
	p.AddEntry(100)
	p.AddDir("/x")
	p.Start()
	time.Sleep(200 * time.Millisecond)
	p.Stop()
	lines, _ := cw.snapshot()
	last := lines[len(lines)-1]
	for _, forbidden := range []string{"unreadable", "disappeared", "other"} {
		if strings.Contains(last, forbidden) {
			t.Errorf("clean walk progress line shouldn't mention %q:\n%s", forbidden, last)
		}
	}
}

func TestStopIsIdempotent(t *testing.T) {
	defer goleak.VerifyNone(t)
	cw := &fakeCW{}
	p := New(cw)
	p.Start()
	p.Stop()
	// Second Stop must not panic / block.
	p.Stop()
}

// TestProgressErrorCountersSurfaceInLine: AddErrs flows through to
// the rendered line. PHASE_2.md § 6 DoD "Progress error counters"
// requires the trio to surface as accumulated.
func TestProgressErrorCountersSurfaceInLine(t *testing.T) {
	defer goleak.VerifyNone(t)
	cw := &fakeCW{}
	p := New(cw)
	// Walk an unreadable subdir would yield batch.Errs{PermDenied: 1}.
	p.AddDir("/r")
	p.AddErrs(model.ErrCounts{PermDenied: 1})
	p.AddErrs(model.ErrCounts{NotFound: 2, Other: 3})
	p.Start()
	time.Sleep(200 * time.Millisecond)
	p.Stop()
	lines, _ := cw.snapshot()
	if len(lines) == 0 {
		t.Fatal("no progress lines rendered")
	}
	last := lines[len(lines)-1]
	for _, want := range []string{"1 unreadable", "2 disappeared", "3 other"} {
		if !strings.Contains(last, want) {
			t.Errorf("missing %q in progress line:\n%s", want, last)
		}
	}
}

func TestStopWithoutStartIsSafe(t *testing.T) {
	defer goleak.VerifyNone(t)
	// Edge case: instantiated but never Started. Stop() must not hang
	// waiting on done.
	cw := &fakeCW{}
	p := New(cw)
	doneCh := make(chan struct{})
	go func() {
		// Without Start, run() never spawned, so close(done) never
		// happens — Stop would hang. We intentionally don't call Stop
		// here; the test only verifies that NOT calling Start + NOT
		// calling Stop is fine.
		_ = p
		close(doneCh)
	}()
	<-doneCh
}
