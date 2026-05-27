package render

import (
	"math/bits"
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
//
// AIDEV-NOTE: Overflow-safe arithmetic via math/bits. `n * BarWidth` would
// overflow signed int64 for n near math.MaxInt64 (sparse-file
// apparent-size values reach there). bits.Mul64 produces the full 128-bit
// product; bits.Div64 divides it by scaleMax with full precision.
// Safety: 0 ≤ n ≤ scaleMax, so n*BarWidth < scaleMax*BarWidth and the
// 128-bit hi-word is < scaleMax — bits.Div64 never panics.
func Bar(n, scaleMax int64) string {
	if scaleMax <= 0 || n <= 0 {
		return strings.Repeat(lightCell, BarWidth)
	}
	if n > scaleMax {
		n = scaleMax
	}
	hi, lo := bits.Mul64(uint64(n), uint64(BarWidth))
	q, _ := bits.Div64(hi, lo, uint64(scaleMax))
	full := int(q)
	if full > BarWidth {
		full = BarWidth
	}
	return strings.Repeat(fullCell, full) + strings.Repeat(lightCell, BarWidth-full)
}

// PadBar pads or truncates s to exactly BarWidth glyphs by appending light
// cells or chopping runes off the right. Helper for callers that mix
// bar-on / bar-off rows in the same column (PHASE_3.md § 4.3).
//
// AIDEV-NOTE: Rune-based, not byte-based — the bar glyphs are multi-byte
// UTF-8, so byte counts would mis-pad after the first cell.
func PadBar(s string) string {
	runes := []rune(s)
	if len(runes) == BarWidth {
		return s
	}
	if len(runes) > BarWidth {
		return string(runes[:BarWidth])
	}
	return s + strings.Repeat(lightCell, BarWidth-len(runes))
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
