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
