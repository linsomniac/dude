package render

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"sort"

	"github.com/jafo/dude/internal/histo"
	"github.com/jafo/dude/internal/model"
	"github.com/jafo/dude/internal/reduce"
)

// JSONOpts tunes JSON-mode rendering.
type JSONOpts struct {
	// TopN truncates each section's entries to the top N (Phase 1: same as
	// flat TopN). Totals are NOT changed by truncation.
	TopN int
	// Sort comparator (Phase 1: KeySize desc).
	Sort SortOpts
}

// JSON emits the SPEC § 9.4 schema v1 to w. operands is the list of
// pre-Clean operand strings in CLI order (used for the top-level "roots"
// array). startedAt is captured by the CLI before the walk so the reducer
// remains timing-agnostic.
//
// The schema is intentionally stable across reruns *except* for the two
// volatile fields started_at and elapsed_ms (SPEC § 9.4 "stable subset");
// StripVolatile parses, deletes those two, and re-encodes for the 10×-
// rerun bit-identity oracle.
func JSON(w io.Writer, result *reduce.Result, operands []string, opts JSONOpts, startedAt time.Time) error {
	out := jsonOutput{
		Schema:      1,
		Roots:       operands,
		StartedAt:   startedAt.UTC().Format(time.RFC3339Nano),
		ElapsedMs:   time.Since(startedAt).Milliseconds(),
		Interrupted: result.Interrupted,
		Totals: jsonTotals{
			Bytes:             result.Totals.Bytes,
			Files:             result.Totals.Files,
			Dirs:              result.Totals.Dirs,
			SkippedUnreadable: result.Totals.PermDenied,
			OtherErrors:       result.Totals.OtherErrors,
		},
	}

	for _, info := range result.Roots {
		section := buildJSONSection(result, info, opts)
		out.Sections = append(out.Sections, section)
		out.Entries = append(out.Entries, section.Entries...)
	}

	if result.Histo != nil {
		out.Histograms = buildJSONHistograms(result.Histo)
	}

	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

func buildJSONSection(result *reduce.Result, info *reduce.RootInfo, opts JSONOpts) jsonSection {
	section := jsonSection{
		Operand:  info.Operand,
		Path:     info.Spec.Path,
		Kind:     kindString(info.Spec.Kind),
		Bytes:    info.Node.Bytes,
		Files:    info.Node.Files,
		OwnBytes: info.Node.OwnBytes,
	}
	if info.AttributedTo >= 0 && info.AttributedTo < len(result.Roots) {
		winner := result.Roots[info.AttributedTo].Operand
		section.AttributedTo = &winner
	}

	switch info.Spec.Kind {
	case model.KindDir:
		rows := DirectChildren(info.Node)
		SortRows(rows, opts.Sort)
		if opts.TopN > 0 && len(rows) > opts.TopN {
			rows = rows[:opts.TopN]
		}
		section.Entries = make([]jsonEntry, 0, len(rows))
		for _, r := range rows {
			section.Entries = append(section.Entries, rowToJSONEntry(r))
		}
	default:
		// Non-directory root: single row from the leaf (if any).
		if len(info.Node.Leaves) == 1 {
			section.Entries = []jsonEntry{rowToJSONEntry(info.Node.Leaves[0])}
		} else {
			section.Entries = []jsonEntry{}
		}
	}
	return section
}

func rowToJSONEntry(r Row) jsonEntry {
	switch x := r.(type) {
	case *model.DirNode:
		return jsonEntry{
			Path:     x.Path,
			Kind:     kindString(model.KindDir),
			Bytes:    x.Bytes,
			Files:    x.Files,
			OwnBytes: x.OwnBytes,
		}
	case *model.LeafResult:
		return jsonEntry{
			Path:     x.FullPath,
			Kind:     kindString(x.Kind),
			Bytes:    x.Bytes,
			Files:    x.Files,
			OwnBytes: x.Bytes,
		}
	default:
		panic(fmt.Sprintf("render: unknown row type %T", r))
	}
}

// kindString maps model.EntryKind to the wire string. Centralized here so
// model.EntryKind stays method-free (PHASE_1.md § 4.1: "no methods on the
// types here; behavior lives in reduce, walk/stdlib, render").
func kindString(k model.EntryKind) string {
	switch k {
	case model.KindFile:
		return "file"
	case model.KindDir:
		return "dir"
	case model.KindSymlink:
		return "symlink"
	case model.KindSpecial:
		return "special"
	}
	return "unknown"
}

// jsonOutput is the schema v1 top-level shape (SPEC § 9.4).
type jsonOutput struct {
	Schema      int             `json:"schema"`
	Roots       []string        `json:"roots"`
	StartedAt   string          `json:"started_at"`
	ElapsedMs   int64           `json:"elapsed_ms"`
	Interrupted bool            `json:"interrupted"`
	Totals      jsonTotals      `json:"totals"`
	Sections    []jsonSection   `json:"sections"`
	Entries     []jsonEntry     `json:"entries"`
	Histograms  *jsonHistograms `json:"histograms,omitempty"`
}

// jsonHistograms mirrors the optional `histograms` block (PHASE_3.md
// § 4.7). Absent when no --histo was enabled (top-level field omitted
// via omitempty).
type jsonHistograms struct {
	Size *jsonHistoSize `json:"size,omitempty"`
	Ext  *jsonHistoExt  `json:"ext,omitempty"`
	Tree *jsonHistoTree `json:"tree,omitempty"`
}

type jsonHistoSize struct {
	Buckets []jsonHistoSizeBucket `json:"buckets"`
}

type jsonHistoSizeBucket struct {
	Name  string `json:"name"`
	Count int64  `json:"count"`
	Bytes int64  `json:"bytes"`
}

type jsonHistoExt struct {
	Stats []jsonHistoExtStat `json:"stats"`
}

type jsonHistoExtStat struct {
	Ext   string `json:"ext"`
	Count int64  `json:"count"`
	Bytes int64  `json:"bytes"`
}

type jsonHistoTree struct {
	Depth  []int64          `json:"depth"`
	Fanout map[string]int64 `json:"fanout"`
}

type jsonTotals struct {
	Bytes             int64 `json:"bytes"`
	Files             int64 `json:"files"`
	Dirs              int64 `json:"dirs"`
	SkippedUnreadable int64 `json:"skipped_unreadable"`
	OtherErrors       int64 `json:"other_errors"`
}

type jsonSection struct {
	Operand      string      `json:"operand"`
	Path         string      `json:"path"`
	Kind         string      `json:"kind"`
	Bytes        int64       `json:"bytes"`
	Files        int64       `json:"files"`
	OwnBytes     int64       `json:"own_bytes"`
	AttributedTo *string     `json:"attributed_to,omitempty"`
	Entries      []jsonEntry `json:"entries"`
}

type jsonEntry struct {
	Path     string `json:"path"`
	Kind     string `json:"kind"`
	Bytes    int64  `json:"bytes"`
	Files    int64  `json:"files"`
	OwnBytes int64  `json:"own_bytes"`
}

// buildJSONHistograms converts a non-nil *histo.Set into the JSON
// histograms shape (PHASE_3.md § 4.7). Fields are non-nil iff the
// corresponding accumulator was enabled. JSON bucket names use ASCII
// (the text renderer uses en-dash + ≥; intentional divergence for
// machine-consumer portability).
func buildJSONHistograms(set *histo.Set) *jsonHistograms {
	if set == nil {
		return nil
	}
	out := &jsonHistograms{}
	if set.Size != nil {
		buckets := make([]jsonHistoSizeBucket, 0, int(histo.NumSizeBuckets))
		for i := 0; i < int(histo.NumSizeBuckets); i++ {
			buckets = append(buckets, jsonHistoSizeBucket{
				Name:  histo.SizeBucketNames[i].JSON,
				Count: set.Size.Counts[i],
				Bytes: set.Size.Bytes[i],
			})
		}
		out.Size = &jsonHistoSize{Buckets: buckets}
	}
	if set.Ext != nil {
		stats := make([]jsonHistoExtStat, 0, len(set.Ext.Stats))
		for _, s := range set.Ext.Stats {
			stats = append(stats, jsonHistoExtStat{
				Ext: s.Ext, Count: s.Count, Bytes: s.Bytes,
			})
		}
		// Sort by Bytes desc, then Ext asc — matches the renderer.
		sort.SliceStable(stats, func(i, j int) bool {
			if stats[i].Bytes != stats[j].Bytes {
				return stats[i].Bytes > stats[j].Bytes
			}
			return stats[i].Ext < stats[j].Ext
		})
		out.Ext = &jsonHistoExt{Stats: stats}
	}
	if set.Tree != nil {
		// Depth: trim trailing zeros so the array length = highest-
		// occupied depth + 1 (PHASE_3.md § 4.7).
		topDepth := -1
		for i := len(set.Tree.DepthCounts) - 1; i >= 0; i-- {
			if set.Tree.DepthCounts[i] != 0 {
				topDepth = i
				break
			}
		}
		depths := make([]int64, 0, topDepth+1)
		for i := 0; i <= topDepth; i++ {
			depths = append(depths, set.Tree.DepthCounts[i])
		}
		fanout := make(map[string]int64, int(histo.NumFanoutBuckets))
		for b := 0; b < int(histo.NumFanoutBuckets); b++ {
			fanout[histo.FanoutBucketNames[b].JSON] = set.Tree.FanoutBuckets[b]
		}
		out.Tree = &jsonHistoTree{Depth: depths, Fanout: fanout}
	}
	return out
}

// StripVolatile parses a Phase 1 JSON document, deletes started_at and
// elapsed_ms, and re-encodes deterministically. Used by the 10×-rerun
// stable-subset bit-identity oracle (SPEC § 9.4 / PHASE_1.md § 6 DoD).
//
// The stable subset is everything except those two timestamp-derived
// fields. Re-encoding uses the same Encoder settings (HTML escapes off,
// 2-space indent) so identical inputs produce identical outputs.
func StripVolatile(raw []byte) ([]byte, error) {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("strip-volatile: %w", err)
	}
	delete(doc, "started_at")
	delete(doc, "elapsed_ms")
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return nil, fmt.Errorf("strip-volatile encode: %w", err)
	}
	return buf.Bytes(), nil
}
