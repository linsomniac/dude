// Package units formats accounted byte counts for human display.
// Supports three modes: IEC (KiB / MiB / GiB / ..., 1024-based), SI
// (kB / MB / GB / ..., 1000-based), and raw bytes. See SPEC.md § 9.1 /
// PHASE_1.md § 4.9 / PHASE_2.md § 4.7.
package units

import (
	"fmt"
	"math"
	"strconv"
)

// absForFormat returns (sign, |n|) safely against math.MinInt64.
//
// AIDEV-NOTE: -math.MinInt64 overflows int64 (still negative); guard by
// substituting MaxInt64 + 1 worth of magnitude via uint64. Accounted
// byte counts are non-negative in practice, but the formatters advertise
// int64 and we test negatives, so the guard is cheap insurance.
func absForFormat(n int64) (neg bool, abs uint64) {
	if n < 0 {
		neg = true
		if n == math.MinInt64 {
			abs = uint64(math.MaxInt64) + 1
		} else {
			abs = uint64(-n)
		}
		return
	}
	return false, uint64(n)
}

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

	neg, abs := absForFormat(n)

	if abs < unit {
		return pad(formatUint(abs, neg, "B"), width)
	}
	// Find the largest suffix whose threshold (unit^i) is ≤ abs.
	div := uint64(unit)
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

// FormatSI formats n as an SI-prefixed (1000-based) string with one
// decimal place: "12.3 MB", "1.0 kB". Note the lowercase "kB" — SI
// convention (kilo is lowercase k); IEC uses uppercase "KiB". Padding
// follows the same width rule as Format.
//
// Edge cases:
//
//	0     → "0 B"
//	999   → "999 B"
//	1000  → "1.0 kB"
//	1024  → "1.0 kB"   (still in [1000, 10000) of base 1000)
func FormatSI(n int64, width int) string {
	const unit = 1000
	suffixes := []string{"B", "kB", "MB", "GB", "TB", "PB", "EB"}

	neg, abs := absForFormat(n)

	if abs < unit {
		return pad(formatUint(abs, neg, "B"), width)
	}
	div := uint64(unit)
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

// Mode selects between the IEC, SI, and raw-bytes display formats. The
// CLI sets it from --bytes / --human / --si; renderers thread it
// through. JSON output does NOT consult Mode (machine consumers always
// see raw int64) — see PHASE_2.md § 4.7.
type Mode int

const (
	// ModeIEC formats with 1024-based prefixes (KiB / MiB / ...). Default.
	ModeIEC Mode = iota
	// ModeSI formats with 1000-based prefixes (kB / MB / ...). --si.
	ModeSI
	// ModeBytes emits raw int64. --bytes.
	ModeBytes
)

// FormatMode dispatches to Format / FormatSI / Bytes based on m.
func FormatMode(m Mode, n int64, width int) string {
	switch m {
	case ModeSI:
		return FormatSI(n, width)
	case ModeBytes:
		return Bytes(n, width)
	default:
		return Format(n, width)
	}
}

func formatUint(abs uint64, neg bool, suffix string) string {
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
