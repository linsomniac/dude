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
