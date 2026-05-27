package render

import (
	"strings"
	"testing"
)

func TestParseColorMode(t *testing.T) {
	cases := []struct {
		in      string
		want    ColorMode
		wantErr bool
	}{
		{"auto", ColorAuto, false},
		{"always", ColorAlways, false},
		{"never", ColorNever, false},
		// Explicit empty value (--color=) MUST error; cobra default
		// backfills "auto" when the flag is omitted but a present-
		// but-empty value is a user error (parallels --sort).
		{"", 0, true},
		{"yes", 0, true},
		{"true", 0, true},
		{"on", 0, true},
	}
	for _, tc := range cases {
		got, err := ParseColorMode(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseColorMode(%q): want error, got nil", tc.in)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseColorMode(%q): %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseColorMode(%q) = %v; want %v", tc.in, got, tc.want)
		}
	}
}

func TestShouldColor(t *testing.T) {
	cases := []struct {
		mode  ColorMode
		isTTY bool
		want  bool
	}{
		{ColorAlways, false, true}, // always: ignore isTTY
		{ColorAlways, true, true},  //
		{ColorNever, true, false},  // never: ignore isTTY
		{ColorNever, false, false}, //
		{ColorAuto, true, true},    // auto: follow isTTY
		{ColorAuto, false, false},  //
	}
	for _, tc := range cases {
		if got := tc.mode.shouldColor(tc.isTTY); got != tc.want {
			t.Errorf("ColorMode(%v).shouldColor(isTTY=%v) = %v; want %v",
				tc.mode, tc.isTTY, got, tc.want)
		}
	}
}

func TestColorizeRespectsEnabledAndNonzero(t *testing.T) {
	// Zero bytes: never colored even when enabled.
	if got := colorize(true, 0, "0 B"); got != "0 B" {
		t.Errorf("colorize(true, 0, ...) = %q; want unchanged", got)
	}
	// Disabled: never colored.
	if got := colorize(false, 100, "100 B"); got != "100 B" {
		t.Errorf("colorize(false, 100, ...) = %q; want unchanged", got)
	}
	// Enabled + nonzero: wrapped with ANSI cyan.
	got := colorize(true, 100, "100 B")
	if !strings.Contains(got, "\x1b[36m") {
		t.Errorf("colorize(true, 100, ...) = %q; missing cyan opening", got)
	}
	if !strings.HasSuffix(got, "\x1b[0m") {
		t.Errorf("colorize(true, 100, ...) = %q; missing reset suffix", got)
	}
	if !strings.Contains(got, "100 B") {
		t.Errorf("colorize(true, 100, ...) = %q; missing payload", got)
	}
}

// TestColorPreservesFormattedString: color wraps whatever the caller
// pre-formatted (IEC, SI, or raw bytes); it doesn't re-format
// (PHASE_2.md § 4.9 codex M2 finding 5).
func TestColorPreservesFormattedString(t *testing.T) {
	for _, payload := range []string{"1.0 KiB", "1.0 kB", "1024"} {
		got := colorize(true, 1024, payload)
		if !strings.Contains(got, payload) {
			t.Errorf("colorize ate the payload %q: got %q", payload, got)
		}
	}
}
