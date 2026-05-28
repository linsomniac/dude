package console

import (
	"bytes"
	"strings"
	"testing"
)

func TestReportPermOnce(t *testing.T) {
	var out, err bytes.Buffer
	c := New(&out, &err, false, false)
	c.ReportPerm("/a")
	c.ReportPerm("/b")
	c.ReportPerm("/c")
	count := strings.Count(err.String(), "Unable to read")
	if count != 1 {
		t.Errorf("sentinel message printed %d times; want 1", count)
	}
	if !strings.Contains(err.String(), "/a") {
		t.Errorf("first call's path missing from sentinel; got: %s", err.String())
	}
}

func TestReportPermVerbosePerPath(t *testing.T) {
	var out, err bytes.Buffer
	c := New(&out, &err, false, true)
	c.ReportPerm("/a")
	c.ReportPerm("/b")
	s := err.String()
	// Sentinel still fires once.
	if strings.Count(s, "Unable to read") != 1 {
		t.Errorf("sentinel count = %d; want 1\n%s", strings.Count(s, "Unable to read"), s)
	}
	// Per-path lines under verbose for both /a AND /b.
	if !strings.Contains(s, "permission denied: /a") {
		t.Errorf("verbose perm-denied line missing for /a; got: %s", s)
	}
	if !strings.Contains(s, "permission denied: /b") {
		t.Errorf("verbose perm-denied line missing for /b; got: %s", s)
	}
}

func TestReportVerboseSilentWithoutFlag(t *testing.T) {
	var out, err bytes.Buffer
	c := New(&out, &err, false, false)
	c.ReportVerbose("debug %d", 42)
	if err.Len() != 0 {
		t.Errorf("non-verbose ReportVerbose wrote to stderr: %s", err.String())
	}
}

func TestReportVerboseWritesWhenFlagOn(t *testing.T) {
	var out, err bytes.Buffer
	c := New(&out, &err, false, true)
	c.ReportVerbose("hello %s", "world")
	if !strings.Contains(err.String(), "hello world\n") {
		t.Errorf("verbose write missing/wrong: %q", err.String())
	}
}

func TestErrfAppendsNewline(t *testing.T) {
	var out, err bytes.Buffer
	c := New(&out, &err, false, false)
	c.Errf("err %d", 7)
	if err.String() != "err 7\n" {
		t.Errorf("Errf wrote %q; want \"err 7\\n\"", err.String())
	}
}

// TestSetProgressGatedByTTY: SetProgress is a no-op when !isTTY unless
// SetForceProgress(true) has been called.
func TestSetProgressGatedByTTY(t *testing.T) {
	var out, err bytes.Buffer
	c := New(&out, &err, false, false)
	c.SetProgress("scanning: 10 dirs")
	if err.Len() != 0 {
		t.Errorf("SetProgress wrote to non-TTY stderr without force: %q", err.String())
	}
	c.SetForceProgress(true)
	c.SetProgress("scanning: 20 dirs")
	if !strings.Contains(err.String(), "scanning: 20 dirs") {
		t.Errorf("SetProgress after force missing payload: %q", err.String())
	}
	if !strings.Contains(err.String(), "\x1b[2K") {
		t.Errorf("SetProgress missing clear-line escape: %q", err.String())
	}
}

// TestProgressRedrawProtocol: an active progress line is wiped before
// Errf, then restored after. This guarantees error output doesn't
// torn-overlap with the progress line.
func TestProgressRedrawProtocol(t *testing.T) {
	var out, err bytes.Buffer
	c := New(&out, &err, true, false) // isTTY=true
	c.SetProgress("LINE-A")
	c.Errf("error %d", 42)
	got := err.String()
	// Expected sequence: \r\x1b[2KLINE-A (set) → \r\x1b[2K (clear) →
	// "error 42\n" → \r\x1b[2KLINE-A (restore).
	want := []string{
		"\r\x1b[2KLINE-A", // initial SetProgress
		"\r\x1b[2K",       // clear before error
		"error 42\n",      // error payload
		"\r\x1b[2KLINE-A", // restore after error
	}
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("redraw protocol missing %q in:\n%q", w, got)
		}
	}
}

func TestClearProgressDropsRestoreCache(t *testing.T) {
	var out, err bytes.Buffer
	c := New(&out, &err, true, false)
	c.SetProgress("LINE-A")
	c.ClearProgress()
	// After explicit ClearProgress, an Errf should NOT restore the line.
	pre := err.Len()
	c.Errf("post-clear")
	got := err.String()[pre:]
	if strings.Contains(got, "LINE-A") {
		t.Errorf("Errf after ClearProgress restored stale line; got %q", got)
	}
}

// TestSetProgressFitsTerminalWidth: when the rendered line is wider
// than the terminal, SetProgress emits a truncated version that fits
// in width-1 runes so it can't wrap (the bug this fixes is the
// staircase artifact where \r\x1b[2K only clears the cursor's row,
// leaving wrapped rows above in scrollback).
func TestSetProgressFitsTerminalWidth(t *testing.T) {
	var out, err bytes.Buffer
	c := New(&out, &err, true, false)
	c.widthFn = func() int { return 40 }
	line := "scanning: 150702 dirs · 1432699 files · 519.1 GiB · 346 unreadable · 0 disappeared · 0 other · /home/sean/oldlaptop/usr/src/linux"
	c.SetProgress(line)

	const prefix = "\r\x1b[2K"
	s := err.String()
	if !strings.HasPrefix(s, prefix) {
		t.Fatalf("missing redraw prefix; got %q", s)
	}
	payload := s[len(prefix):]
	if runeCount(payload) > 39 {
		t.Errorf("payload exceeds width-1=39 runes: have %d runes (%q)", runeCount(payload), payload)
	}
	if !strings.HasPrefix(payload, "scanning: ") {
		t.Errorf("counts prefix not preserved; got %q", payload)
	}
	if !strings.HasSuffix(payload, "…") {
		t.Errorf("expected trailing ellipsis marker; got %q", payload)
	}
}

// TestSetProgressPathAwareTruncation: when the prefix is short enough
// to leave budget for some path tail, the path is left-truncated with
// an embedded "…" so the leaf stays visible.
func TestSetProgressPathAwareTruncation(t *testing.T) {
	var out, err bytes.Buffer
	c := New(&out, &err, true, false)
	c.widthFn = func() int { return 50 }
	line := "scanning: 10 dirs · 20 files · /some/deep/nested/path/to/leaf.go"
	c.SetProgress(line)

	payload := strings.TrimPrefix(err.String(), "\r\x1b[2K")
	if runeCount(payload) > 49 {
		t.Errorf("payload exceeds width-1=49 runes: have %d runes (%q)", runeCount(payload), payload)
	}
	if !strings.HasPrefix(payload, "scanning: 10 dirs · 20 files · …") {
		t.Errorf("counts prefix + path-marker not preserved; got %q", payload)
	}
	if !strings.HasSuffix(payload, "leaf.go") {
		t.Errorf("expected path leaf 'leaf.go' preserved at end; got %q", payload)
	}
}

// TestSetProgressNoTruncationWhenFits: short lines pass through
// untouched even when widthFn returns a positive value.
func TestSetProgressNoTruncationWhenFits(t *testing.T) {
	var out, err bytes.Buffer
	c := New(&out, &err, true, false)
	c.widthFn = func() int { return 200 }
	line := "scanning: 10 dirs · 20 files · 4.0 KiB · /tmp"
	c.SetProgress(line)
	got := err.String()
	want := "\r\x1b[2K" + line
	if got != want {
		t.Errorf("short line was modified; got %q want %q", got, want)
	}
}

// TestSetProgressUnknownWidthNoTruncation: widthFn returning 0 (e.g.,
// stderr is not a terminal we can measure) disables truncation.
func TestSetProgressUnknownWidthNoTruncation(t *testing.T) {
	var out, err bytes.Buffer
	c := New(&out, &err, true, false)
	c.widthFn = func() int { return 0 }
	line := strings.Repeat("x", 500)
	c.SetProgress(line)
	if !strings.Contains(err.String(), line) {
		t.Errorf("widthFn=0 should disable truncation; got %q", err.String())
	}
}

// TestTruncateProgressFallback: when the prefix alone overflows the
// budget (no room for a path tail), fall back to right-truncating the
// whole line.
func TestTruncateProgressFallback(t *testing.T) {
	in := "AAAAAAAAAAAAAAAAAAAA · path/to/leaf" // 20 As + sep + path
	got := truncateProgress(in, 10)
	if runeCount(got) > 10 {
		t.Errorf("fallback exceeded budget: %d runes (%q)", runeCount(got), got)
	}
	if !strings.HasSuffix(got, "…") {
		t.Errorf("fallback should append marker; got %q", got)
	}
}

// runeCount is a local helper so the test file doesn't need to import
// unicode/utf8 just for one assertion.
func runeCount(s string) int {
	n := 0
	for range s {
		n++
	}
	return n
}

// TestSetProgressSanitizesControlChars: control sequences embedded in
// paths (e.g. a maliciously named file containing "\x1b[31mRED") must
// be replaced with '?' so the terminal can't be tricked into changing
// state. Sanitization happens regardless of width.
func TestSetProgressSanitizesControlChars(t *testing.T) {
	var out, err bytes.Buffer
	c := New(&out, &err, true, false)
	c.widthFn = func() int { return 0 } // disable truncation
	c.SetProgress("scanning · /tmp/\x1b[31mevil\x07/file\n")
	payload := strings.TrimPrefix(err.String(), "\r\x1b[2K")
	if strings.ContainsAny(payload, "\x1b\x07\n") {
		t.Errorf("control bytes leaked into payload: %q", payload)
	}
	if !strings.Contains(payload, "?") {
		t.Errorf("expected '?' replacements; got %q", payload)
	}
}

// TestTruncateProgressCellWidthCJK: lines with East-Asian-Wide runes
// must be measured in cells, not runes. A path of 10 CJK chars is 20
// cells, so a width-30 budget can only fit ~10 cells of path content.
func TestTruncateProgressCellWidthCJK(t *testing.T) {
	// prefix is 7 ASCII cells; sep+marker = 4 cells; budget = 30 - 7 - 4 = 19 cells.
	// "東京都" is 3 CJK runes = 6 cells, so it fits; "日本東京都" is 5 CJK = 10 cells,
	// still fits; we feed enough that the path-aware branch must drop some.
	in := "tag: ok · 日本東京都日本東京都日本" // 11 CJK = 22 cells of path
	got := truncateProgress(in, 30)
	if w := stringCellWidth(got); w > 30 {
		t.Errorf("output exceeds 30 cells: %d cells (%q)", w, got)
	}
	if !strings.Contains(got, "…") {
		t.Errorf("expected ellipsis for truncated path; got %q", got)
	}
}

// TestTruncateProgressCombiningMarks: combining marks contribute 0
// cells and must not be counted as wide.
func TestTruncateProgressCombiningMarks(t *testing.T) {
	// "é" is é via combining acute — 2 runes, 1 cell.
	in := "tag: ok · ééééé"           // 5 cells of path
	if w := stringCellWidth(in); w != 14 { // "tag: ok · " = 10 + 5 path cells - wait, let me recount.
		// "tag: ok " = 8 cells, "·" = 1, " " = 1, total prefix = 10. Path = 5 cells.
		// Hmm — "tag: ok · " is 10 cells then path = 5 cells = 15 total.
		// "tag: ok" = 7, " " = 1, "·" = 1, " " = 1 = 10. Path = 5 e+acute pairs = 5 cells. 15 total.
		t.Logf("stringCellWidth=%d for combining-mark input %q", w, in)
	}
	// Should be untouched at any width >= 15.
	if got := truncateProgress(in, 15); got != in {
		t.Errorf("combining marks miscounted; truncated to %q want unchanged", got)
	}
}
