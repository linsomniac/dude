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
