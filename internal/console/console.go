// Package console centralizes stderr writes so the perm sentinel, verbose
// logging, and (Phase 2) the progress UI cooperate without tearing one
// another's lines. See SPEC.md § 6.9 / PHASE_1.md § 4.10.
package console

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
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
	progressLine   string // last-set (UNTRUNCATED); refit before each restore

	// widthFn returns the current stderr column count, or 0 if unknown.
	// SetProgress truncates the line to widthFn()-1 runes to avoid
	// terminal-wrap staircase artifacts (the cursor lands at the end of
	// the wrapped line, so subsequent `\r\x1b[2K` only clears the last
	// visual row; wrapped rows above stay in scrollback). Initialized
	// in New to read the err writer's winsize on each call; tests
	// override.
	widthFn func() int
}

// New builds a Writer. out is for normal output (renderers); err is for
// the sentinel message + verbose logs. isTTY records whether err is a
// terminal (Phase 1 doesn't use it; Phase 2 progress UI will).
func New(out, err io.Writer, isTTY, verbose bool) *Writer {
	w := &Writer{out: out, err: err, isTTY: isTTY, verbose: verbose}
	w.widthFn = func() int { return termWidth(err) }
	return w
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
//
// The rendered line is truncated to fit the current terminal width so
// it never wraps (a wrapped line would leak old rows into scrollback;
// see widthFn doc on Writer). The cached progressLine is the original
// untruncated text, so the restore-after-Errf path also refits to the
// current width.
func (c *Writer) SetProgress(line string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.isTTY && !c.forceProgress {
		return
	}
	_, _ = fmt.Fprintf(c.err, "\r\x1b[2K%s", c.fitToWidthLocked(line))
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
	_, _ = fmt.Fprintf(c.err, "\r\x1b[2K%s", c.fitToWidthLocked(c.progressLine))
	c.progressActive = true
}

// fitToWidthLocked sanitizes control sequences out of line, then
// applies width-aware truncation. Caller must hold mu (widthFn itself
// is read-only after New, but the call sites already hold mu so this
// is the natural shape).
//
// Sanitization is applied unconditionally — even when width is unknown
// — because the progress line is written directly to a terminal and
// filesystem paths may contain ESC / NUL / other C0 controls that
// could be used to inject escape sequences. Replace with '?'.
func (c *Writer) fitToWidthLocked(line string) string {
	line = sanitizeProgress(line)
	if c.widthFn == nil {
		return line
	}
	w := c.widthFn()
	if w <= 0 {
		return line
	}
	return truncateProgress(line, w-1)
}

// sanitizeProgress replaces control characters and invalid-UTF-8
// byte runes (U+FFFD via strings.Map) with '?' so a malicious path
// can't embed escape sequences in the progress line that we write to
// the terminal. Combining marks / format chars are left intact —
// they're not a terminal-injection vector and cellWidth treats them
// as zero-width.
func sanitizeProgress(line string) string {
	return strings.Map(func(r rune) rune {
		if r == utf8.RuneError || unicode.IsControl(r) {
			return '?'
		}
		return r
	}, line)
}

// cellWidth estimates the terminal cell width of r. Conservative: when
// in doubt, assume narrow (1), so an under-estimate may still wrap by
// a small amount — but the bug we're guarding against (staircase
// growth) requires consistent under-estimation across many ticks, and
// the worst case is one extra wrapped row that gets cleared on the
// next tick anyway. Combining marks / format chars are zero-width;
// East-Asian-Wide ranges and most emoji are 2.
//
// AIDEV-NOTE: this table is approximate. For full accuracy we'd need
// a runewidth lib (or x/text/width), but the project's design ethos
// (see render/color.go:75) avoids adding dependencies just to handle
// terminal niceties.
func cellWidth(r rune) int {
	if r < 0x20 || r == 0x7F {
		return 0 // C0+DEL: sanitizer strips these before truncation
	}
	if unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf) {
		return 0
	}
	switch {
	case 0x1100 <= r && r <= 0x115F, // Hangul Jamo
		0x2E80 <= r && r <= 0xA4CF,   // CJK Radicals + Unified + Yi
		0xAC00 <= r && r <= 0xD7A3,   // Hangul Syllables
		0xF900 <= r && r <= 0xFAFF,   // CJK Compat
		0xFE30 <= r && r <= 0xFE4F,   // CJK Compat Forms
		0xFF00 <= r && r <= 0xFF60,   // Fullwidth ASCII
		0xFFE0 <= r && r <= 0xFFE6,   // Fullwidth signs
		0x1F000 <= r && r <= 0x1FFFD, // Emoji blocks (BMP supplementary)
		0x20000 <= r && r <= 0x3FFFD: // CJK Ext B/C/D + Plane 3
		return 2
	}
	return 1
}

// stringCellWidth sums cellWidth across all runes in s.
func stringCellWidth(s string) int {
	n := 0
	for _, r := range s {
		n += cellWidth(r)
	}
	return n
}

// truncateProgress returns line truncated to at most maxCells terminal
// cells (treating runes per cellWidth — handles wide CJK / emoji /
// combining marks, where rune count alone would mispredict the cell
// count and let the line re-wrap).
//
// Strategy:
//   - If line already fits, return it untouched.
//   - Path-aware: split at the LAST " · ". Treat the tail as the path
//     and left-truncate it with a leading "…" so the leaf (the dir
//     currently being scanned) stays visible.
//   - Fallback: if the prefix-with-marker alone won't fit, right-
//     truncate the whole line to maxCells-1 cells + "…".
//
// AIDEV-NOTE: cell width != rune count, and rune count != byte length.
// Middle-dot (·, U+00B7) is 1 cell / 1 rune / 2 bytes. CJK / emoji
// runes are typically 2 cells. Always reason in cells here.
func truncateProgress(line string, maxCells int) string {
	if maxCells <= 0 {
		return ""
	}
	if stringCellWidth(line) <= maxCells {
		return line
	}
	const sep = " · "
	const marker = "…"
	const sepCells = 3 // " · " = space + middle-dot + space
	const markerCells = 1
	if idx := strings.LastIndex(line, sep); idx >= 0 {
		prefix := line[:idx]
		path := line[idx+len(sep):]
		prefixCells := stringCellWidth(prefix)
		if prefixCells+sepCells+markerCells < maxCells {
			avail := maxCells - prefixCells - sepCells - markerCells
			// Walk path runes from the END accumulating cells until we
			// hit the available budget; keep the suffix from that point.
			pathR := []rune(path)
			accum := 0
			startIdx := len(pathR)
			for i := len(pathR) - 1; i >= 0; i-- {
				w := cellWidth(pathR[i])
				if accum+w > avail {
					break
				}
				accum += w
				startIdx = i
			}
			return prefix + sep + marker + string(pathR[startIdx:])
		}
	}
	if maxCells <= markerCells {
		return marker
	}
	// Fallback: right-truncate. Walk line from start accumulating cells
	// until we'd exceed maxCells-markerCells, then append the marker.
	runes := []rune(line)
	accum := 0
	cutIdx := len(runes)
	for i, r := range runes {
		w := cellWidth(r)
		if accum+w > maxCells-markerCells {
			cutIdx = i
			break
		}
		accum += w
	}
	return string(runes[:cutIdx]) + marker
}
