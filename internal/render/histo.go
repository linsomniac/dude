package render

import (
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/jafo/dude/internal/histo"
	"github.com/jafo/dude/internal/units"
)

// HistoOpts tunes histogram block rendering (PHASE_3.md § 4.6).
type HistoOpts struct {
	UnitsMode   units.Mode
	Color       ColorMode
	StdoutIsTTY bool
}

// extRenderCap is the renderer's top-N truncation for the ext histogram
// block. JSON output emits all extensions; the text block shows only the
// top N by Bytes desc (Phase 3 design choice).
const extRenderCap = 20

// Histograms writes each enabled histogram as a block to w, in stable
// order: size, ext, tree. A nil-or-empty set is a no-op. Returns early on
// first I/O error.
func Histograms(w io.Writer, set *histo.Set, opts HistoOpts) error {
	if set == nil {
		return nil
	}
	if set.Size != nil {
		if _, err := fmt.Fprintln(w); err != nil {
			return err
		}
		if err := renderSize(w, set.Size, opts); err != nil {
			return err
		}
	}
	if set.Ext != nil {
		if _, err := fmt.Fprintln(w); err != nil {
			return err
		}
		if err := renderExt(w, set.Ext, opts); err != nil {
			return err
		}
	}
	if set.Tree != nil {
		if _, err := fmt.Fprintln(w); err != nil {
			return err
		}
		if err := renderTreeHisto(w, set.Tree, opts); err != nil {
			return err
		}
	}
	return nil
}

// renderSize emits the size-bucket block (SPEC § 9.3 layout).
//
// AIDEV-NOTE: bar column width is 20 glyphs (per-bucket, scaled to the
// bucket with the largest Counts value). Bars use the same glyph set as
// --bars but are always present in histogram blocks.
func renderSize(w io.Writer, h *histo.Size, opts HistoOpts) error {
	var totalFiles, totalBytes int64
	for i := 0; i < int(histo.NumSizeBuckets); i++ {
		totalFiles += h.Counts[i]
		totalBytes += h.Bytes[i]
	}
	if _, err := fmt.Fprintf(w, "File size distribution (%s files, %s):\n",
		formatGrouped(totalFiles), units.FormatMode(opts.UnitsMode, totalBytes, 0)); err != nil {
		return err
	}
	// Bar column scaled to largest Counts value.
	var maxCount int64
	for i := 0; i < int(histo.NumSizeBuckets); i++ {
		if h.Counts[i] > maxCount {
			maxCount = h.Counts[i]
		}
	}
	const barW = 20
	for i := 0; i < int(histo.NumSizeBuckets); i++ {
		name := histo.SizeBucketNames[i].Text
		count := h.Counts[i]
		bytesStr := units.FormatMode(opts.UnitsMode, h.Bytes[i], 0)
		bar := histoBar(count, maxCount, barW)
		if _, err := fmt.Fprintf(w, "  %-13s %10s  %s  %s\n", name, formatGrouped(count), bar, bytesStr); err != nil {
			return err
		}
	}
	return nil
}

// renderExt emits the per-extension block, top-N by Bytes desc.
func renderExt(w io.Writer, h *histo.Ext, opts HistoOpts) error {
	stats := make([]*histo.ExtStat, 0, len(h.Stats))
	var totalBytes int64
	for _, s := range h.Stats {
		stats = append(stats, s)
		totalBytes += s.Bytes
	}
	sort.SliceStable(stats, func(i, j int) bool {
		if stats[i].Bytes != stats[j].Bytes {
			return stats[i].Bytes > stats[j].Bytes
		}
		return stats[i].Ext < stats[j].Ext
	})

	header := "Top extensions:"
	if len(stats) > extRenderCap {
		header = fmt.Sprintf("Top extensions (showing %d of %d):", extRenderCap, len(stats))
	}
	if _, err := fmt.Fprintln(w, header); err != nil {
		return err
	}
	limit := len(stats)
	if limit > extRenderCap {
		limit = extRenderCap
	}
	for i := 0; i < limit; i++ {
		s := stats[i]
		name := "." + s.Ext
		if s.Ext == "" {
			name = "(none)"
		}
		pct := 0.0
		if totalBytes > 0 {
			pct = float64(s.Bytes) / float64(totalBytes) * 100
		}
		bytesStr := units.FormatMode(opts.UnitsMode, s.Bytes, 0)
		if _, err := fmt.Fprintf(w, "  %-14s %5.1f%%  %10s  %s files\n", name, pct, bytesStr, formatGrouped(s.Count)); err != nil {
			return err
		}
	}
	return nil
}

// renderTreeHisto emits the depth + fanout block. Both columns are
// rendered uncolored regardless of --color (SPEC § 9.3; SIZE-column-only
// color rule from Phase 2).
//
// AIDEV-NOTE: 4-bucket fanout split is the Phase 3 contract. Trouble-spot
// annotation fires on ≥100 row when its count is positive.
func renderTreeHisto(w io.Writer, h *histo.Tree, opts HistoOpts) error {
	_ = opts
	if _, err := fmt.Fprintln(w, "Tree shape:"); err != nil {
		return err
	}
	// Print every depth that has nonzero count, ascending.
	for d := 0; d < len(h.DepthCounts); d++ {
		if h.DepthCounts[d] == 0 {
			continue
		}
		if _, err := fmt.Fprintf(w, "  depth %2d  %8s dirs\n", d, formatGrouped(h.DepthCounts[d])); err != nil {
			return err
		}
	}
	// Print each fanout bucket in canonical order, skipping zero-count.
	for b := 0; b < int(histo.NumFanoutBuckets); b++ {
		if h.FanoutBuckets[b] == 0 {
			continue
		}
		annotation := ""
		if histo.FanoutBucket(b) == histo.Fanout100Plus {
			annotation = "   ← potential trouble spots"
		}
		name := histo.FanoutBucketNames[b].Text
		if _, err := fmt.Fprintf(w, "  fanout %-6s  %8s dirs%s\n", name, formatGrouped(h.FanoutBuckets[b]), annotation); err != nil {
			return err
		}
	}
	return nil
}

// formatGrouped formats n as a thousands-grouped decimal string ("1,204,332").
// Matches SPEC § 9.3's worked example. Negative inputs (shouldn't happen for
// counts) are passed through to fmt.Sprintf as-is.
//
// AIDEV-NOTE: pure-Go implementation rather than fmt's locale-aware
// %d formatter (Go's stdlib doesn't expose locale grouping); the comma
// separator is intentional and consistent with SPEC.
func formatGrouped(n int64) string {
	if n < 0 {
		return "-" + formatGrouped(-n)
	}
	s := fmt.Sprintf("%d", n)
	if len(s) <= 3 {
		return s
	}
	var b strings.Builder
	off := len(s) % 3
	if off > 0 {
		b.WriteString(s[:off])
		if len(s) > off {
			b.WriteByte(',')
		}
	}
	for i := off; i < len(s); i += 3 {
		b.WriteString(s[i : i+3])
		if i+3 < len(s) {
			b.WriteByte(',')
		}
	}
	return b.String()
}

// histoBar returns a `barW`-glyph bar scaled n / scaleMax. Same floor
// rule as render.Bar but parameterized on width.
func histoBar(n, scaleMax int64, barW int) string {
	if scaleMax <= 0 || n <= 0 {
		return strings.Repeat(lightCell, barW)
	}
	if n > scaleMax {
		n = scaleMax
	}
	full := int((n * int64(barW)) / scaleMax)
	if full > barW {
		full = barW
	}
	return strings.Repeat(fullCell, full) + strings.Repeat(lightCell, barW-full)
}
