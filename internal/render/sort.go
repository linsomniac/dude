package render

import (
	"fmt"
	"sort"

	"github.com/jafo/dude/internal/model"
)

// ParseSortOpts converts CLI strings (`--sort=...`, `--reverse`) into
// a SortOpts. Returns an error for unknown keys; callers should print
// + exit 1 (matches PHASE_2.md § 4.10).
//
// AIDEV-NOTE: Cobra's default value supplies "size" when --sort is
// omitted, so we deliberately do NOT accept "" here — an explicit
// --sort= (empty value) is a user error, not a request for default.
func ParseSortOpts(key string, reverse bool) (SortOpts, error) {
	switch key {
	case "size":
		return SortOpts{Key: KeySize, Reverse: reverse}, nil
	case "name":
		return SortOpts{Key: KeyName, Reverse: reverse}, nil
	case "count":
		return SortOpts{Key: KeyCount, Reverse: reverse}, nil
	default:
		return SortOpts{}, fmt.Errorf("invalid --sort=%q (want: size|name|count)", key)
	}
}

// SortKey selects the primary sort field for the renderer. Phase 1 wires
// only KeySize (the default); KeyName / KeyCount are exercised by tests
// here so Phase 2 can wire --sort and --reverse without re-validating the
// comparator. (SPEC § 6.8 ordering table.)
type SortKey int

const (
	KeySize SortKey = iota
	KeyName
	KeyCount
)

// SortOpts controls a single sort pass.
type SortOpts struct {
	Key     SortKey
	Reverse bool // flips primary only; tiebreaks remain ascending
}

// Row is the input to LessFn: either a *model.DirNode or a *model.LeafResult.
// (SPEC § 6.8: "Rows are always DirNode or LeafResult — never Entry, which
// is the walker's wire type, not a render type.")
type Row any

// canonical extracts the (path, rootIdx) tiebreak pair from a row,
// regardless of concrete type. Panics on unknown types — internal invariant.
func canonical(row Row) (path string, idx int) {
	switch x := row.(type) {
	case *model.DirNode:
		return x.Path, x.RootIdx
	case *model.LeafResult:
		if x.Parent != nil {
			return x.FullPath, x.Parent.RootIdx
		}
		return x.FullPath, 0
	default:
		panic("render: canonical called with unknown row type")
	}
}

// rowBytes / rowFiles extract primary-sort values.
func rowBytes(row Row) int64 {
	switch x := row.(type) {
	case *model.DirNode:
		return x.Bytes
	case *model.LeafResult:
		return x.Bytes
	default:
		return 0
	}
}

func rowFiles(row Row) int64 {
	switch x := row.(type) {
	case *model.DirNode:
		return x.Files
	case *model.LeafResult:
		return x.Files
	default:
		return 0
	}
}

// LessFn returns a comparator that orders rows per SPEC § 6.8:
//
//	size  → Bytes desc, path asc (lex), rootIdx asc
//	name  → path asc (lex), rootIdx asc
//	count → Files desc, path asc (lex), rootIdx asc
//
// --reverse flips ONLY the primary key. Tiebreaks remain ascending so
// equal-primary rows still appear in a deterministic order.
func LessFn(opts SortOpts) func(a, b Row) bool {
	return func(a, b Row) bool {
		switch opts.Key {
		case KeyName:
			pa, ia := canonical(a)
			pb, ib := canonical(b)
			if pa != pb {
				if opts.Reverse {
					return pa > pb
				}
				return pa < pb
			}
			return ia < ib
		case KeyCount:
			fa, fb := rowFiles(a), rowFiles(b)
			if fa != fb {
				if opts.Reverse {
					return fa < fb
				}
				return fa > fb
			}
			pa, ia := canonical(a)
			pb, ib := canonical(b)
			if pa != pb {
				return pa < pb
			}
			return ia < ib
		default: // KeySize
			ba, bb := rowBytes(a), rowBytes(b)
			if ba != bb {
				if opts.Reverse {
					return ba < bb
				}
				return ba > bb
			}
			pa, ia := canonical(a)
			pb, ib := canonical(b)
			if pa != pb {
				return pa < pb
			}
			return ia < ib
		}
	}
}

// SortRows sorts a slice of rows in place under the given opts. Convenience
// for the flat / JSON renderers.
func SortRows(rows []Row, opts SortOpts) {
	less := LessFn(opts)
	sort.SliceStable(rows, func(i, j int) bool { return less(rows[i], rows[j]) })
}

// DirectChildren returns the direct children of a DirNode as a Row slice:
// every entry in node.Children plus every entry in node.Leaves. This is
// what a section's row list looks like for the flat renderer.
func DirectChildren(node *model.DirNode) []Row {
	if node == nil {
		return nil
	}
	out := make([]Row, 0, len(node.Children)+len(node.Leaves))
	for _, c := range node.Children {
		out = append(out, c)
	}
	for _, l := range node.Leaves {
		out = append(out, l)
	}
	return out
}
