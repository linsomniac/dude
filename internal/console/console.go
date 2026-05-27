// Package console centralizes stderr writes so the perm sentinel, verbose
// logging, and (Phase 2) the progress UI cooperate without tearing one
// another's lines. See SPEC.md § 6.9 / PHASE_1.md § 4.10.
package console

import (
	"fmt"
	"io"
	"sync"
)

// Writer is a per-run console output handle. Each invocation (CLI or test)
// builds its own; there is no package-global state — the permOnce gate
// is scoped to one Writer (SPEC § 6.9 AIDEV-NOTE: "Per-run state, not
// package-global").
type Writer struct {
	mu       sync.Mutex
	out, err io.Writer
	isTTY    bool
	verbose  bool

	permOnce sync.Once

	// Phase 2 progress UI state (PHASE_2.md § 4.6). SetProgress writes
	// `\r\x1b[2K<line>` on the err stream; any Errf/Report* call clears
	// the line first via the redraw protocol so error output never
	// torn-overlaps a live progress line.
	forceProgress  bool   // set by --progress=always; bypasses isTTY check on the err stream
	progressActive bool   // a progress line is currently displayed
	progressLine   string // last-set; for restore after error output
}

// New builds a Writer. out is for normal output (renderers); err is for
// the sentinel message + verbose logs. isTTY records whether err is a
// terminal (Phase 1 doesn't use it; Phase 2 progress UI will).
func New(out, err io.Writer, isTTY, verbose bool) *Writer {
	return &Writer{out: out, err: err, isTTY: isTTY, verbose: verbose}
}

// Out returns the stdout writer (mu-guarded by callers if they care; the
// renderers serialize on Out themselves since only one renderer runs).
func (c *Writer) Out() io.Writer { return c.out }

// Err returns the stderr writer.
func (c *Writer) Err() io.Writer { return c.err }

// IsVerbose reports whether --verbose was set.
func (c *Writer) IsVerbose() bool { return c.verbose }

// Errf writes one line to stderr, serialized against ReportPerm /
// ReportVerbose / progress writes. The format string should NOT include
// a trailing newline — Errf appends one. If a progress line is
// currently displayed, it's cleared first, the message written, then
// the progress line is restored (PHASE_2.md § 4.6 redraw protocol).
func (c *Writer) Errf(format string, args ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clearProgressLocked()
	_, _ = fmt.Fprintf(c.err, format+"\n", args...)
	c.restoreProgressLocked()
}

// ReportPerm prints the first-time EACCES/EPERM sentinel message exactly
// once per Writer (sync.Once-gated). Subsequent calls are no-ops. Under
// --verbose, every call ALSO logs the path explicitly.
//
// AIDEV-NOTE: this does NOT keep a count — counts come from the
// reducer's aggregated ErrCounts.PermDenied (SPEC § 6.9 single-source-
// of-truth note). The walker drives this hook on every EACCES it sees,
// even though only the first call prints.
func (c *Writer) ReportPerm(path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clearProgressLocked()
	c.permOnce.Do(func() {
		_, _ = fmt.Fprintf(c.err,
			"Unable to read %s, output will omit unreadable entries, use sudo for more complete output\n",
			path)
	})
	if c.verbose {
		// In verbose mode, log every perm error path (the sentinel
		// already fired once; this is the per-path tail). Calling under
		// the same mu ensures no torn lines.
		_, _ = fmt.Fprintf(c.err, "permission denied: %s\n", path)
	}
	c.restoreProgressLocked()
}

// ReportVerbose logs an informational line iff --verbose. Mu-guarded so
// concurrent writers don't interleave half-lines. The format string
// should NOT include a trailing newline — ReportVerbose appends one.
func (c *Writer) ReportVerbose(format string, args ...any) {
	if !c.verbose {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clearProgressLocked()
	_, _ = fmt.Fprintf(c.err, format+"\n", args...)
	c.restoreProgressLocked()
}

// SetForceProgress is set by --progress=always so SetProgress writes
// even when err is not a TTY. PHASE_2.md § 4.6.
func (c *Writer) SetForceProgress(force bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.forceProgress = force
}

// SetProgress writes a progress line on err: `\r\x1b[2K<line>`. mu-
// guarded so Errf/Report* can't tear it. No-op when isTTY=false unless
// SetForceProgress(true) was called.
func (c *Writer) SetProgress(line string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.isTTY && !c.forceProgress {
		return
	}
	_, _ = fmt.Fprintf(c.err, "\r\x1b[2K%s", line)
	c.progressLine = line
	c.progressActive = true
}

// ClearProgress wipes the current progress line. Idempotent; safe to
// call at end-of-run before the renderer writes to stdout.
func (c *Writer) ClearProgress() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clearProgressLocked()
	// After an explicit ClearProgress, do NOT restore on next Errf —
	// callers that want the line back must SetProgress again. So clear
	// the cached line.
	c.progressLine = ""
}

// clearProgressLocked emits the wipe escape if a progress line is
// currently displayed. Caller must hold mu.
func (c *Writer) clearProgressLocked() {
	if !c.progressActive {
		return
	}
	_, _ = fmt.Fprint(c.err, "\r\x1b[2K")
	c.progressActive = false
}

// restoreProgressLocked re-emits the most-recent progress line if it
// was active before the wipe. Caller must hold mu.
func (c *Writer) restoreProgressLocked() {
	if c.progressLine == "" {
		return
	}
	if !c.isTTY && !c.forceProgress {
		return
	}
	_, _ = fmt.Fprintf(c.err, "\r\x1b[2K%s", c.progressLine)
	c.progressActive = true
}
