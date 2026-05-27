// Package units formats accounted byte counts for human display. Phase 1
// supports IEC (KiB / MiB / GiB / ...) and raw bytes; SI is Phase 2.
// See SPEC.md § 9.1 / PHASE_1.md § 4.9.
package units

import (
	"fmt"
	"strconv"
)

// Format formats n as an IEC-prefixed string with one decimal place (e.g.
// "12.3 GiB") right-padded to at least width characters. Width ≤ 0 means
// no padding. The IEC ladder is B → KiB → MiB → GiB → TiB → PiB → EiB.
//
// Edge cases:
//
//	0     → "0 B"
//	1023  → "1023 B"
//	1024  → "1.0 KiB"
func Format(n int64, width int) string {
	const unit = 1024
	suffixes := []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB", "EiB"}

	var (
		neg = false
		abs = n
	)
	if n < 0 {
		neg = true
		abs = -n
	}

	if abs < unit {
		return pad(formatInt(abs, neg, "B"), width)
	}
	// Find the largest suffix whose threshold (unit^i) is ≤ abs.
	div := int64(unit)
	exp := 1
	for n2 := abs / unit; n2 >= unit && exp < len(suffixes)-1; n2 /= unit {
		div *= unit
		exp++
	}
	val := float64(abs) / float64(div)
	sign := ""
	if neg {
		sign = "-"
	}
	return pad(fmt.Sprintf("%s%.1f %s", sign, val, suffixes[exp]), width)
}

// Bytes formats n as a raw decimal integer right-padded to at least width
// characters. Width ≤ 0 means no padding.
func Bytes(n int64, width int) string {
	return pad(strconv.FormatInt(n, 10), width)
}

func formatInt(abs int64, neg bool, suffix string) string {
	if neg {
		return fmt.Sprintf("-%d %s", abs, suffix)
	}
	return fmt.Sprintf("%d %s", abs, suffix)
}

func pad(s string, width int) string {
	if width <= 0 || len(s) >= width {
		return s
	}
	return fmt.Sprintf("%*s", width, s)
}
