package render

import (
	"strings"
)

// BarWidth is the fixed bar column width in glyphs (PHASE_3.md § 4.3).
// SPEC § 9.1 shows the same width in worked examples. Not user-tunable
// in Phase 3.
const BarWidth = 6

// fullCell / lightCell glyphs. UTF-8 multi-byte — render to terminals as
// 1 column each on TTYs that honor East Asian Width tables. Worst-case
// degenerate terminals may render them at half-width; documented limitation.
const (
	fullCell  = "█" // U+2588 — 3 bytes
	lightCell = "░" // U+2591 — 3 bytes
)

// Bar returns the BarWidth-glyph bar for value n against scaleMax. n/scaleMax
// = full ratio; floor(ratio * BarWidth) cells are full, the rest are light.
//
// AIDEV-NOTE: floor (not round) so a 0.99-of-max row shows 5/6 full (one
// short of all-full) and the "this is not the biggest" visual cue is
// preserved. Round would collapse anything ≥0.917-of-max to a full bar.
// scaleMax <= 0 returns all-light so the column always renders at width
// even when every displayed row is zero.
func Bar(n, scaleMax int64) string {
	if scaleMax <= 0 || n <= 0 {
		return strings.Repeat(lightCell, BarWidth)
	}
	if n > scaleMax {
		n = scaleMax
	}
	full := int((n * int64(BarWidth)) / scaleMax)
	if full > BarWidth {
		full = BarWidth
	}
	return strings.Repeat(fullCell, full) + strings.Repeat(lightCell, BarWidth-full)
}

// FullBar returns BarWidth full cells. Used for the per-operand row in
// tree mode, where the operand row is special-cased to always render
// as full when it has bytes (PHASE_3.md § 4.5 step 6).
func FullBar() string {
	return strings.Repeat(fullCell, BarWidth)
}

// LightBar returns BarWidth light cells. Used for zero-byte rows.
func LightBar() string {
	return strings.Repeat(lightCell, BarWidth)
}
