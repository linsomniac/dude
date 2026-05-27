package units

import (
	"math"
	"strings"
	"testing"
)

// TestFormatMinInt64 covers the math.MinInt64 boundary: naive `-n` for
// int64 overflows back to MinInt64, so absForFormat must promote to
// uint64 to render the magnitude correctly. Test both IEC and SI.
func TestFormatMinInt64(t *testing.T) {
	got := Format(math.MinInt64, 0)
	// Should NOT contain double-minus (proxy for the overflow bug).
	if strings.Contains(got, "--") {
		t.Errorf("Format(MinInt64) = %q; contains '--' (overflow signature)", got)
	}
	// Must start with a single minus and be non-empty.
	if !strings.HasPrefix(got, "-") {
		t.Errorf("Format(MinInt64) = %q; want leading '-'", got)
	}
	got = FormatSI(math.MinInt64, 0)
	if strings.Contains(got, "--") {
		t.Errorf("FormatSI(MinInt64) = %q; contains '--' (overflow signature)", got)
	}
	if !strings.HasPrefix(got, "-") {
		t.Errorf("FormatSI(MinInt64) = %q; want leading '-'", got)
	}
}

func TestFormatIEC(t *testing.T) {
	cases := []struct {
		n    int64
		want string
	}{
		{0, "0 B"},
		{1, "1 B"},
		{1023, "1023 B"},
		{1024, "1.0 KiB"},
		{1536, "1.5 KiB"},
		{1024 * 1024, "1.0 MiB"},
		{1024 * 1024 * 1024, "1.0 GiB"},
		{1024 * 1024 * 1024 * 1024, "1.0 TiB"},
		{12 * 1024 * 1024 * 1024, "12.0 GiB"},
		{12_300_000_000, "11.5 GiB"}, // 11.456... GiB rounds to 11.5
		{-1024, "-1.0 KiB"},
	}
	for _, tc := range cases {
		if got := Format(tc.n, 0); got != tc.want {
			t.Errorf("Format(%d, 0) = %q; want %q", tc.n, got, tc.want)
		}
	}
}

func TestFormatPad(t *testing.T) {
	if got := Format(1024, 10); got != "   1.0 KiB" {
		t.Errorf("Format(1024, 10) = %q; want %q", got, "   1.0 KiB")
	}
	if got := Format(1024, -1); got != "1.0 KiB" {
		t.Errorf("Format(1024, -1) = %q; want %q (no pad)", got, "1.0 KiB")
	}
}

func TestBytes(t *testing.T) {
	cases := []struct {
		n    int64
		w    int
		want string
	}{
		{0, 0, "0"},
		{1024, 0, "1024"},
		{1024, 8, "    1024"},
		{-100, 0, "-100"},
	}
	for _, tc := range cases {
		if got := Bytes(tc.n, tc.w); got != tc.want {
			t.Errorf("Bytes(%d, %d) = %q; want %q", tc.n, tc.w, got, tc.want)
		}
	}
}

func TestFormatSI(t *testing.T) {
	cases := []struct {
		n    int64
		want string
	}{
		{0, "0 B"},
		{1, "1 B"},
		{999, "999 B"},
		{1000, "1.0 kB"},
		{1024, "1.0 kB"}, // SI: 1024 / 1000 = 1.024 → "1.0 kB"
		{1500, "1.5 kB"},
		{1_000_000, "1.0 MB"},
		{1_000_000_000, "1.0 GB"},
		{12_300_000_000, "12.3 GB"},
		{-1000, "-1.0 kB"},
	}
	for _, tc := range cases {
		if got := FormatSI(tc.n, 0); got != tc.want {
			t.Errorf("FormatSI(%d, 0) = %q; want %q", tc.n, got, tc.want)
		}
	}
}

func TestFormatSIVsIEC(t *testing.T) {
	// At 1024, IEC = 1.0 KiB, SI = 1.0 kB. Casing matters.
	if got := Format(1024, 0); got != "1.0 KiB" {
		t.Errorf("IEC(1024)=%q", got)
	}
	if got := FormatSI(1024, 0); got != "1.0 kB" {
		t.Errorf("SI(1024)=%q", got)
	}
	// At 1000, IEC = "1000 B" (below 1024 threshold), SI = "1.0 kB".
	if got := Format(1000, 0); got != "1000 B" {
		t.Errorf("IEC(1000)=%q", got)
	}
	if got := FormatSI(1000, 0); got != "1.0 kB" {
		t.Errorf("SI(1000)=%q", got)
	}
}

func TestFormatModeDispatch(t *testing.T) {
	cases := []struct {
		m    Mode
		n    int64
		want string
	}{
		{ModeIEC, 1024, "1.0 KiB"},
		{ModeSI, 1024, "1.0 kB"},
		{ModeBytes, 1024, "1024"},
		{ModeIEC, 0, "0 B"},
		{ModeSI, 0, "0 B"},
		{ModeBytes, 0, "0"},
	}
	for _, tc := range cases {
		if got := FormatMode(tc.m, tc.n, 0); got != tc.want {
			t.Errorf("FormatMode(%v, %d, 0) = %q; want %q", tc.m, tc.n, got, tc.want)
		}
	}
}
