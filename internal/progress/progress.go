// Package progress drives the live `dude` progress line. The reducer's
// Phase A hooks here (AddEntry / AddErrs / AddDir); a ticker goroutine
// reads the atomics on a 100 ms cadence and re-renders the line via
// ConsoleWriter.SetProgress. See PHASE_2.md § 4.5 / SPEC § 6.7.
package progress

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jafo/dude/internal/model"
	"github.com/jafo/dude/internal/units"
)

// ConsoleWriter is the subset of internal/console.Writer that progress
// needs. Defined here so the package has no import cycle and tests can
// substitute a fake.
type ConsoleWriter interface {
	SetProgress(line string)
	ClearProgress()
}

// Progress is the per-run progress driver. New + Start once; Stop
// before the renderer writes (Stop is the hard barrier — a deferred
// Stop runs AFTER the renderer and can splat the table; the CLI MUST
// call Stop explicitly before invoking the renderer). PHASE_2.md § 4.5.
type Progress struct {
	files         atomic.Int64
	bytes         atomic.Int64
	dirs          atomic.Int64
	errPermDenied atomic.Int64
	errNotFound   atomic.Int64
	errOther      atomic.Int64
	currentPath   atomic.Pointer[string]

	cw       ConsoleWriter
	stop     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
	started  atomic.Bool // set true by Start; Stop is a no-op when false
}

// New builds a Progress backed by cw. Counters start at zero; the
// caller must call Start to spawn the ticker.
func New(cw ConsoleWriter) *Progress {
	return &Progress{
		cw:   cw,
		stop: make(chan struct{}),
		done: make(chan struct{}),
	}
}

// AddEntry increments per-entry counters: bytes accounted + file count.
// Called from the reducer's Phase A on every Entry. Non-blocking.
func (p *Progress) AddEntry(bytes int64) {
	if p == nil {
		return
	}
	p.bytes.Add(bytes)
	p.files.Add(1)
}

// AddErrs forwards per-batch error counts. Called from Phase A on
// every batch with non-zero Errs. Non-blocking.
func (p *Progress) AddErrs(errs model.ErrCounts) {
	if p == nil {
		return
	}
	if errs.PermDenied != 0 {
		p.errPermDenied.Add(int64(errs.PermDenied))
	}
	if errs.NotFound != 0 {
		p.errNotFound.Add(int64(errs.NotFound))
	}
	if errs.Other != 0 {
		p.errOther.Add(int64(errs.Other))
	}
}

// AddDir bumps the dir count and updates the currently-walking path.
// Called from Phase A on every Continued:false batch (so a 4096-split
// big dir still counts as one dir). Non-blocking.
func (p *Progress) AddDir(path string) {
	if p == nil {
		return
	}
	p.dirs.Add(1)
	p.currentPath.Store(&path)
}

// Start spawns the ticker goroutine. Call once.
func (p *Progress) Start() {
	if p == nil {
		return
	}
	p.started.Store(true)
	go p.run()
}

// Stop signals the ticker to exit and waits for it. MUST be called
// before the renderer writes (the CLI calls Stop explicitly after
// reducer.Run returns; the deferred Stop is belt-and-suspenders for
// panics/early-exit). Idempotent + concurrency-safe — multiple
// goroutines may call Stop() and all will wait for the ticker to exit
// before returning (sync.Once gates the close; every caller waits on
// p.done).
//
// AIDEV-NOTE: an earlier select/close pattern was racy — two
// concurrent callers could both pass the select and the second would
// panic closing an already-closed channel; alternatively, a caller
// arriving after another's close would return without waiting on
// p.done, defeating the synchronization barrier semantics.
func (p *Progress) Stop() {
	if p == nil {
		return
	}
	// Stop without a prior Start would block forever on p.done since
	// run() never spawned. Make it a safe no-op.
	if !p.started.Load() {
		return
	}
	p.stopOnce.Do(func() { close(p.stop) })
	<-p.done
}

func (p *Progress) run() {
	defer close(p.done)
	// Render immediately so even very fast walks emit at least one
	// progress line (otherwise --progress=always on a sub-100ms walk
	// would be invisible). The ticker keeps refreshing afterwards.
	p.render()
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-p.stop:
			// Final clear so the renderer starts on a clean line.
			p.cw.ClearProgress()
			return
		case <-t.C:
			p.render()
		}
	}
}

func (p *Progress) render() {
	files := p.files.Load()
	bytes := p.bytes.Load()
	dirs := p.dirs.Load()
	perm := p.errPermDenied.Load()
	miss := p.errNotFound.Load()
	other := p.errOther.Load()
	var pathStr string
	if ptr := p.currentPath.Load(); ptr != nil {
		pathStr = *ptr
	}
	// Base line: dirs · files · bytes.
	line := fmt.Sprintf("scanning: %d dirs · %d files · %s",
		dirs, files, units.Format(bytes, 0))
	// Error trio appended only when non-zero (clean walks stay quiet).
	if perm|miss|other != 0 {
		line += fmt.Sprintf(" · %d unreadable · %d disappeared · %d other",
			perm, miss, other)
	}
	line += " · " + pathStr
	p.cw.SetProgress(line)
}
