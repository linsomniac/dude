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

// TreeOpts mirrors FlatOpts plus tree-specific knobs (PHASE_3.md § 4.5).
type TreeOpts struct {
	ApparentSize bool
	UnitsMode    units.Mode
	TopN         int
	Sort         SortOpts
	Color        ColorMode
	StdoutIsTTY  bool
	Bars         bool
	Depth        int // 0 = operand row only; positive = N levels of children
}

// Tree writes the tree output (SPEC § 9.2 / PHASE_3.md § 4.5).
//
// Layout:
//   - Each operand renders as a sized row: "SIZE [BAR] /operand/path"
//     (NOT an unsized "<operand>:" header).
//   - --depth=0 renders only the operand row per operand.
//   - Direct children: "├── SIZE [BAR] NAME" for all but the last; "└── ..."
//     for the last. Prefix carries "│   " / "    " per ancestor branch.
//   - --top N: applied per-node child list.
//   - Bars: per-node child-list scaling; operand row is special-cased
//     (FullBar when Bytes>0, LightBar when 0) per PHASE_3.md § 4.5 step 6.
//   - Footer: same as flat (divider + totals + elapsed).
//
// Non-directory operands (file / symlink-not-followed / special) render
// as a single leaf row, mirroring flat-mode's renderLeafRootSection.
func Tree(w io.Writer, result *reduce.Result, opts TreeOpts, startedAt time.Time) error {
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
	for i, info := range result.Roots {
		if err := renderTreeSection(w, result, info, opts); err != nil {
			return err
		}
		if i+1 < len(result.Roots) {
			if _, err := fmt.Fprintln(w); err != nil {
				return err
			}
		}
	}
	if _, err := fmt.Fprintln(w, strings.Repeat("─", 60)); err != nil {
		return err
	}
	return renderTreeFooter(w, result, opts, startedAt)
}

func renderTreeSection(w io.Writer, result *reduce.Result, info *reduce.RootInfo, opts TreeOpts) error {
	// Non-directory operand: render as single leaf row (mirrors flat-mode
	// renderLeafRootSection). PHASE_3.md § 4.5 step 2.
	if info.Spec.Kind != model.KindDir {
		return renderTreeLeafOperand(w, result, info, opts)
	}
	// Directory operand: sized row + descendants.
	node := info.Node
	if err := renderTreeOperandRow(w, node, info, opts); err != nil {
		return err
	}
	if info.AttributedTo >= 0 && info.AttributedTo < len(result.Roots) {
		winner := result.Roots[info.AttributedTo].Operand
		if _, err := fmt.Fprintf(w, "  (root inode attributed to operand: %s)\n", winner); err != nil {
			return err
		}
	}
	if opts.Depth > 0 {
		// Recurse into children with empty prefix (next level is depth 1
		// in the displayed-tree sense).
		return renderTreeChildren(w, node, "", 1, opts)
	}
	return nil
}

func renderTreeLeafOperand(w io.Writer, result *reduce.Result, info *reduce.RootInfo, opts TreeOpts) error {
	// Mirrors flat.go's renderLeafRootSection but uses Tree's option set.
	if len(info.Node.Leaves) == 0 {
		size := treeFormatBytes(0, opts)
		barPart := ""
		if opts.Bars {
			barPart = LightBar() + "  "
		}
		_, err := fmt.Fprintf(w, "%s  %s%s  (not walked — interrupted)\n", size, barPart, info.Spec.Path)
		return err
	}
	leaf := info.Node.Leaves[0]
	size := treeFormatBytes(leaf.Bytes, opts)
	barPart := ""
	if opts.Bars {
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

// renderTreeOperandRow emits the operand's sized row (no branch prefix,
// since it's the section root). The operand bar is special-cased per
// PHASE_3.md § 4.5 step 6.
func renderTreeOperandRow(w io.Writer, node *model.DirNode, info *reduce.RootInfo, opts TreeOpts) error {
	_ = info
	size := treeFormatBytes(node.Bytes, opts)
	barPart := ""
	if opts.Bars {
		if node.Bytes > 0 {
			barPart = FullBar() + "  "
		} else {
			barPart = LightBar() + "  "
		}
	}
	_, err := fmt.Fprintf(w, "%s  %s%s\n", size, barPart, node.Path)
	return err
}

// renderTreeChildren walks node's children, applying sort + top-N, and
// recursing up to opts.Depth levels deep. `level` is the displayed depth
// of the children being rendered (1 = direct children of operand).
func renderTreeChildren(w io.Writer, node *model.DirNode, prefix string, level int, opts TreeOpts) error {
	if level > opts.Depth {
		return nil
	}
	rows := DirectChildren(node)
	SortRows(rows, opts.Sort)
	if opts.TopN > 0 && len(rows) > opts.TopN {
		rows = rows[:opts.TopN]
	}
	var sectionMax int64
	if opts.Bars {
		sectionMax = sectionMaxBytes(rows)
	}
	for i, r := range rows {
		isLast := i == len(rows)-1
		branch := "├── "
		nextPrefix := prefix + "│   "
		if isLast {
			branch = "└── "
			nextPrefix = prefix + "    "
		}
		if err := renderTreeRow(w, r, prefix+branch, sectionMax, opts); err != nil {
			return err
		}
		// Recurse only into directory children.
		if dn, ok := r.(*model.DirNode); ok {
			if err := renderTreeChildren(w, dn, nextPrefix, level+1, opts); err != nil {
				return err
			}
		}
	}
	return nil
}

// renderTreeRow emits one descendant row. SPEC § 9.2 column order:
//
//	<prefix>SIZE  [BAR  ]NAME
//
// i.e. branch glyphs come FIRST, then size, then bar (when --bars), then
// basename. The operand-root row (rendered separately by renderTreeOperandRow)
// has no prefix.
func renderTreeRow(w io.Writer, r Row, fullPrefix string, sectionMax int64, opts TreeOpts) error {
	switch x := r.(type) {
	case *model.DirNode:
		barPart := ""
		if opts.Bars {
			barPart = Bar(x.Bytes, sectionMax) + "  "
		}
		// Use basename only for tree (the prefix gives full path context).
		name := lastSegment(x.Path)
		_, err := fmt.Fprintf(w, "%s%s  %s%s\n", fullPrefix, treeFormatBytes(x.Bytes, opts), barPart, name)
		return err
	case *model.LeafResult:
		barPart := ""
		if opts.Bars {
			barPart = Bar(x.Bytes, sectionMax) + "  "
		}
		_, err := fmt.Fprintf(w, "%s%s  %s%s\n", fullPrefix, treeFormatBytes(x.Bytes, opts), barPart, x.Name)
		return err
	default:
		return fmt.Errorf("tree: unknown row type %T", r)
	}
}

// lastSegment returns the basename component of path (handles trailing
// slashes implicitly by filepath.Base).
func lastSegment(path string) string {
	if i := strings.LastIndex(path, "/"); i >= 0 && i+1 < len(path) {
		return path[i+1:]
	}
	return path
}

func treeFormatBytes(n int64, opts TreeOpts) string {
	formatted := units.FormatMode(opts.UnitsMode, n, 0)
	return colorize(opts.Color.shouldColor(opts.StdoutIsTTY), n, formatted)
}

func renderTreeFooter(w io.Writer, result *reduce.Result, opts TreeOpts, startedAt time.Time) error {
	// Reuse flat's footer logic by constructing an equivalent FlatOpts —
	// the footer doesn't care about tree-specific knobs.
	flatOpts := FlatOpts{
		UnitsMode:   opts.UnitsMode,
		Color:       opts.Color,
		StdoutIsTTY: opts.StdoutIsTTY,
	}
	return renderFooter(w, result, flatOpts, startedAt)
}
