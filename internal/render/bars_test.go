package render

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// TestBarRatios verifies the floor-based glyph allocation.
func TestBarRatios(t *testing.T) {
	cases := []struct {
		n, max   int64
		wantFull int
	}{
		{0, 100, 0}, // zero → all light
		{100, 100, 6},
		{50, 100, 3},
		{99, 100, 5},  // floor: 99/100*6 = 5.94 → 5
		{1, 100, 0},   // floor: 0.06 → 0
		{17, 100, 1},  // floor: 1.02 → 1
		{83, 100, 4},  // floor: 4.98 → 4
		{200, 100, 6}, // n > max → clamped
	}
	for _, tc := range cases {
		got := Bar(tc.n, tc.max)
		gotFull := strings.Count(got, fullCell)
		gotLight := strings.Count(got, lightCell)
		if gotFull != tc.wantFull || gotLight != BarWidth-tc.wantFull {
			t.Errorf("Bar(%d, %d): full=%d light=%d (want full=%d light=%d) raw=%q",
				tc.n, tc.max, gotFull, gotLight, tc.wantFull, BarWidth-tc.wantFull, got)
		}
		if utf8.RuneCountInString(got) != BarWidth {
			t.Errorf("Bar(%d, %d): rune count = %d, want %d (%q)", tc.n, tc.max, utf8.RuneCountInString(got), BarWidth, got)
		}
	}
}

// TestBarZeroScale verifies scaleMax<=0 returns all-light at full width.
func TestBarZeroScale(t *testing.T) {
	for _, max := range []int64{0, -1, -1000} {
		got := Bar(100, max)
		if strings.Count(got, lightCell) != BarWidth {
			t.Errorf("Bar(100, %d) = %q, want all-light", max, got)
		}
		if utf8.RuneCountInString(got) != BarWidth {
			t.Errorf("Bar(100, %d) rune count = %d", max, utf8.RuneCountInString(got))
		}
	}
}

// TestBarUTF8ByteLength verifies the layout-code-expected byte length.
func TestBarUTF8ByteLength(t *testing.T) {
	// Each cell is 3 UTF-8 bytes; BarWidth=6; total = 18 bytes.
	got := Bar(50, 100)
	if len(got) != BarWidth*3 {
		t.Errorf("Bar byte length = %d, want %d", len(got), BarWidth*3)
	}
}

// TestBarOverflowSafe verifies Bar handles huge inputs (sparse-file
// apparent-size values can reach near math.MaxInt64) without panicking
// or producing negative full counts.
func TestBarOverflowSafe(t *testing.T) {
	const maxInt64 = int64(1<<63 - 1)
	cases := []struct {
		n, max   int64
		wantFull int
	}{
		{maxInt64, maxInt64, BarWidth},         // top-of-range max equals scale
		{maxInt64 / 4, maxInt64 / 4, BarWidth}, // codex's panic example
		{maxInt64 / 2, maxInt64, 2},            // half: (maxInt64/2 * 6) / maxInt64 = 2.999..., floor=2
		{maxInt64 - 1, maxInt64, BarWidth - 1}, // just under max: 5/6
	}
	for _, tc := range cases {
		got := Bar(tc.n, tc.max)
		gotFull := strings.Count(got, fullCell)
		if gotFull != tc.wantFull {
			t.Errorf("Bar(%d, %d): full=%d, want=%d", tc.n, tc.max, gotFull, tc.wantFull)
		}
		if utf8.RuneCountInString(got) != BarWidth {
			t.Errorf("Bar(%d, %d) rune count = %d", tc.n, tc.max, utf8.RuneCountInString(got))
		}
	}
}

// TestPadBar verifies rune-based padding/truncation to BarWidth.
func TestPadBar(t *testing.T) {
	// Pad an empty string up to BarWidth light cells.
	got := PadBar("")
	if utf8.RuneCountInString(got) != BarWidth || strings.Count(got, lightCell) != BarWidth {
		t.Errorf("PadBar(\"\") = %q", got)
	}
	// Pass-through if already BarWidth.
	in := strings.Repeat(fullCell, BarWidth)
	if got := PadBar(in); got != in {
		t.Errorf("PadBar(full) = %q, want unchanged", got)
	}
	// Truncate an over-long input.
	long := strings.Repeat(fullCell, BarWidth+3)
	got = PadBar(long)
	if utf8.RuneCountInString(got) != BarWidth {
		t.Errorf("PadBar(long) rune count = %d, want %d", utf8.RuneCountInString(got), BarWidth)
	}
	// Mix: 2 full + pad to BarWidth.
	got = PadBar(fullCell + fullCell)
	if utf8.RuneCountInString(got) != BarWidth {
		t.Errorf("PadBar(2-full) rune count = %d", utf8.RuneCountInString(got))
	}
	if strings.Count(got, fullCell) != 2 || strings.Count(got, lightCell) != BarWidth-2 {
		t.Errorf("PadBar(2-full) = %q", got)
	}
}

// TestFullBar verifies FullBar() returns all-full cells.
func TestFullBar(t *testing.T) {
	got := FullBar()
	if strings.Count(got, fullCell) != BarWidth {
		t.Errorf("FullBar = %q", got)
	}
	if utf8.RuneCountInString(got) != BarWidth {
		t.Errorf("FullBar rune count = %d", utf8.RuneCountInString(got))
	}
}

// TestLightBar verifies LightBar() returns all-light cells.
func TestLightBar(t *testing.T) {
	got := LightBar()
	if strings.Count(got, lightCell) != BarWidth {
		t.Errorf("LightBar = %q", got)
	}
}
