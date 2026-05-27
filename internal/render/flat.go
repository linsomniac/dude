package render

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jafo/dude/internal/model"
	"github.com/jafo/dude/internal/reduce"
	"github.com/jafo/dude/internal/units"
)

// FlatOpts tunes flat-output rendering.
type FlatOpts struct {
	// ApparentSize is informational here (the reducer has already applied
	// the mode); kept so renderers can stamp the output if they want.
	ApparentSize bool
	// UnitsMode picks the size-display format: IEC (default), SI, or raw
	// bytes (PHASE_2.md § 4.7). JSON output is unaffected — schema v1
	// always emits raw int64.
	UnitsMode units.Mode
	// TopN truncates each section's row list to the top N rows; 0 = no
	// truncation. Truncation does NOT change the section's or run-wide
	// totals (PHASE_1.md § 6 DoD).
	TopN int
	// Sort is the per-section comparator.
	Sort SortOpts
	// Color selects SIZE-column ANSI policy (PHASE_2.md § 4.9).
	// Effective output is gated by StdoutIsTTY under ColorAuto.
	Color       ColorMode
	StdoutIsTTY bool
	// Bars enables the inline size-bar column between SIZE and PATH
	// (PHASE_3.md § 4.4). Scaled per-section to the largest row in
	// that section's displayed rows (after sort + --top truncation).
	Bars bool
}

// Flat writes the canonical flat-mode output to w (SPEC § 9.1).
//
// Layout:
//
//   - Single-operand directory run: no section header; the section's
//     direct children (sorted, --top N applied) form the only block.
//   - Multi-operand run: each operand has a header line `<operand>:`
//     above its block, separated by a blank line. Non-directory roots
//     render as a single row using the leaf (no header).
//   - Operand whose root inode was attributed elsewhere appends a
//     trailing "(root inode attributed to operand: <other>)" line.
//
// Footer: totals + elapsed; `(interrupted)` appended if cancelled.
//
// startedAt is captured by the CLI just before the first walk so the
// reducer can stay timing-agnostic (PHASE_1.md § 4.8).
func Flat(w io.Writer, result *reduce.Result, opts FlatOpts, startedAt time.Time) error {
	// Color the SIZE header when color is enabled so a `--color=always
	// | head -1` smoke shows ANSI on the very first line (PHASE_2.md
	// § 9 verification snippet). Uses the same cyan-when-active style
	// as the per-row SIZE column. Passes n=1 to colorize so the
	// nonzero-only gate admits the header.
	//
	// With --bars, the BAR column appears between SIZE and PATH
	// (PHASE_3.md § 4.4); the literal "BAR" header column is left
	// uncolored (the SIZE-column-only colorization rule).
	sizeHeader := "SIZE"
	if opts.Color.shouldColor(opts.StdoutIsTTY) {
		sizeHeader = colorize(true, 1, "SIZE")
	}
	var header string
	if opts.Bars {
		header = sizeHeader + "  BAR     PATH"
	} else {
		header = sizeHeader + "  PATH"
	}
	if _, err := fmt.Fprintln(w, header); err != nil {
		return err
	}
	multi := len(result.Roots) > 1
	for i, info := range result.Roots {
		if err := renderSection(w, result, info, opts, multi); err != nil {
			return err
		}
		if multi && i+1 < len(result.Roots) {
			if _, err := fmt.Fprintln(w); err != nil {
				return err
			}
		}
	}
	// Divider line before footer (SPEC § 9.1).
	if _, err := fmt.Fprintln(w, strings.Repeat("─", 60)); err != nil {
		return err
	}
	if err := renderFooter(w, result, opts, startedAt); err != nil {
		return err
	}
	return nil
}

func renderSection(w io.Writer, result *reduce.Result, info *reduce.RootInfo, opts FlatOpts, multi bool) error {
	switch info.Spec.Kind {
	case model.KindDir:
		return renderDirSection(w, result, info, opts, multi)
	default:
		return renderLeafRootSection(w, result, info, opts, multi)
	}
}

func renderDirSection(w io.Writer, result *reduce.Result, info *reduce.RootInfo, opts FlatOpts, multi bool) error {
	if multi {
		if _, err := fmt.Fprintf(w, "%s:\n", info.Operand); err != nil {
			return err
		}
	}
	rows := DirectChildren(info.Node)
	SortRows(rows, opts.Sort)
	if opts.TopN > 0 && len(rows) > opts.TopN {
		rows = rows[:opts.TopN]
	}
	// Per-section bar scaling: largest displayed row in this section.
	// Computed AFTER sort + top-N truncation so the visible rows determine
	// the scale (PHASE_3.md § 4.4). Only computed when --bars is on; in
	// the default no-bars path this is a no-op.
	var sectionMax int64
	if opts.Bars {
		sectionMax = sectionMaxBytes(rows)
	}
	for _, r := range rows {
		if err := renderRow(w, r, opts, sectionMax); err != nil {
			return err
		}
	}
	if info.AttributedTo >= 0 && info.AttributedTo < len(result.Roots) {
		winner := result.Roots[info.AttributedTo].Operand
		if _, err := fmt.Fprintf(w, "  (root inode attributed to operand: %s)\n", winner); err != nil {
			return err
		}
	}
	return nil
}

// sectionMaxBytes returns the largest Bytes value among rows, or 0 if empty.
func sectionMaxBytes(rows []Row) int64 {
	var m int64
	for _, r := range rows {
		b := rowBytes(r)
		if b > m {
			m = b
		}
	}
	return m
}

func renderLeafRootSection(w io.Writer, result *reduce.Result, info *reduce.RootInfo, opts FlatOpts, multi bool) error {
	_ = multi
	// Non-directory root: render either the single leaf (normal case) or
	// a "(not walked — interrupted)" placeholder row.
	if len(info.Node.Leaves) == 0 {
		// Cancelled before dispatch.
		size := formatBytes(0, opts)
		barPart := ""
		if opts.Bars {
			barPart = LightBar() + "  "
		}
		_, err := fmt.Fprintf(w, "%s  %s%s  (not walked — interrupted)\n", size, barPart, info.Spec.Path)
		return err
	}
	leaf := info.Node.Leaves[0]
	size := formatBytes(leaf.Bytes, opts)
	barPart := ""
	if opts.Bars {
		// A leaf-as-operand row is the only row in its section; render
		// as full when it has bytes, light when zero.
		if leaf.Bytes > 0 {
			barPart = FullBar() + "  "
		} else {
			barPart = LightBar() + "  "
		}
	}
	if _, err := fmt.Fprintf(w, "%s  %s%s\n", size, barPart, leaf.FullPath); err != nil {
		return err
	}
	if info.AttributedTo >= 0 && info.AttributedTo < len(result.Roots) {
		winner := result.Roots[info.AttributedTo].Operand
		if _, err := fmt.Fprintf(w, "  (root inode attributed to operand: %s)\n", winner); err != nil {
			return err
		}
	}
	return nil
}

func renderRow(w io.Writer, r Row, opts FlatOpts, sectionMax int64) error {
	switch x := r.(type) {
	case *model.DirNode:
		barPart := ""
		if opts.Bars {
			barPart = Bar(x.Bytes, sectionMax) + "  "
		}
		_, err := fmt.Fprintf(w, "%s  %s%s\n", formatBytes(x.Bytes, opts), barPart, x.Path)
		return err
	case *model.LeafResult:
		barPart := ""
		if opts.Bars {
			barPart = Bar(x.Bytes, sectionMax) + "  "
		}
		_, err := fmt.Fprintf(w, "%s  %s%s\n", formatBytes(x.Bytes, opts), barPart, x.FullPath)
		return err
	default:
		return fmt.Errorf("render: unknown row type %T", r)
	}
}

func formatBytes(n int64, opts FlatOpts) string {
	// Format FIRST (honors --si / --bytes), then optionally wrap with
	// ANSI. Inverting the order would force IEC and silently regress
	// --si / --bytes (PHASE_2.md § 4.9 codex M2 finding 5).
	formatted := units.FormatMode(opts.UnitsMode, n, 0)
	return colorize(opts.Color.shouldColor(opts.StdoutIsTTY), n, formatted)
}

func renderFooter(w io.Writer, result *reduce.Result, opts FlatOpts, startedAt time.Time) error {
	elapsedSec := time.Since(startedAt).Seconds()
	footer := fmt.Sprintf("%s total · %d files · %d dirs",
		formatBytes(result.Totals.Bytes, opts),
		result.Totals.Files, result.Totals.Dirs)
	if result.Totals.PermDenied > 0 {
		footer += fmt.Sprintf(" · %d unreadable", result.Totals.PermDenied)
	}
	if result.Totals.NotFound > 0 {
		footer += fmt.Sprintf(" · %d disappeared", result.Totals.NotFound)
	}
	if result.Totals.OtherErrors > 0 {
		footer += fmt.Sprintf(" · %d other errors", result.Totals.OtherErrors)
	}
	footer += fmt.Sprintf(" · %.2fs", elapsedSec)
	if result.Interrupted {
		footer += " · (interrupted)"
	}
	_, err := fmt.Fprintln(w, footer)
	return err
}
