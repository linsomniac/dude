// Package histo holds the size-bucket, per-extension, and depth/fanout
// histogram accumulators. Each is updated inside the Reducer (no separate
// goroutines, no sync.Map). See SPEC.md § 6.6 and § 9.3.
//
// AIDEV-NOTE: Histograms are reducer-internal state — never mutated from
// the walker. A disabled histogram (nil pointer) is a no-op everywhere.
// All Add* methods are guarded by nil-receiver checks so the reducer can
// call them unconditionally without branching on enabled-ness.
package histo

import (
	"path/filepath"
	"strings"
)

// SizeBucket enumerates the fixed byte-count buckets (SPEC § 6.6 + Phase 3
// design choice for right-exclusive boundaries).
type SizeBucket int

// Right-exclusive boundary checks (PHASE_3.md § 1).
const (
	Bucket0_1KiB      SizeBucket = iota // [0, 1<<10)
	Bucket1_10KiB                       // [1<<10, 10<<10)
	Bucket10_100KiB                     // [10<<10, 100<<10)
	Bucket100KiB_1MiB                   // [100<<10, 1<<20)
	Bucket1_10MiB                       // [1<<20, 10<<20)
	Bucket10_100MiB                     // [10<<20, 100<<20)
	Bucket100MiB_1GiB                   // [100<<20, 1<<30)
	Bucket1_10GiB                       // [1<<30, 10<<30)
	Bucket10GiBPlus                     // [10<<30, ∞)
	NumSizeBuckets
)

// SizeBucketNames maps each bucket to its human-readable label (renderer)
// and a parallel ASCII label (JSON). The renderer uses en-dash for ranges
// and `<` / `≥` for unbounded edges; JSON uses ASCII hyphen and `+` for
// portability (PHASE_3.md § 4.7).
var SizeBucketNames = [NumSizeBuckets]struct{ Text, JSON string }{
	Bucket0_1KiB:      {"<1 KiB", "<1 KiB"},
	Bucket1_10KiB:     {"1–10 KiB", "1-10 KiB"},
	Bucket10_100KiB:   {"10–100 KiB", "10-100 KiB"},
	Bucket100KiB_1MiB: {"100 KiB–1 MiB", "100 KiB-1 MiB"},
	Bucket1_10MiB:     {"1–10 MiB", "1-10 MiB"},
	Bucket10_100MiB:   {"10–100 MiB", "10-100 MiB"},
	Bucket100MiB_1GiB: {"100 MiB–1 GiB", "100 MiB-1 GiB"},
	Bucket1_10GiB:     {"1–10 GiB", "1-10 GiB"},
	Bucket10GiBPlus:   {"≥10 GiB", "10 GiB+"},
}

// Size holds count + accounted bytes per bucket. The reducer applies the
// full leaf-inclusion predicate before calling AddFile:
//
//	include iff Leaf.Files > 0 && (!opts.Shallow || Leaf.Parent.Depth == 0)
//
// The Files>0 component picks owners under default dedup (every sighting
// under -l); the shallow component restricts to operand-root direct
// children so Σ size.bucket.count matches shallow totals.files exactly.
// Under these predicates, Σ size.bucket.count == totals.files in ALL four
// combinations of -l × --shallow. See PHASE_3.md § 4.2.2 for the reducer
// hook that owns the predicate.
type Size struct {
	Counts [NumSizeBuckets]int64
	Bytes  [NumSizeBuckets]int64
}

// AddFile classifies a single accounted leaf into its bucket. Caller must
// apply the full leaf-inclusion predicate (Files>0 AND optional shallow
// gate) before calling — see the Size type comment above and PHASE_3.md
// § 4.2.2.
//
// AIDEV-NOTE: The inclusion predicate is enforced in the reducer, not
// here; AddFile takes any non-negative byte count and classifies it.
// Zero-byte values still land in Bucket0_1KiB by construction — useful
// for -l runs where every sighting (including zero-byte files) gets
// counted.
func (s *Size) AddFile(bytes int64) {
	if s == nil {
		return
	}
	b := classifyBucket(bytes)
	s.Counts[b]++
	s.Bytes[b] += bytes
}

// classifyBucket returns the right-exclusive bucket containing n.
func classifyBucket(n int64) SizeBucket {
	switch {
	case n < 1<<10:
		return Bucket0_1KiB
	case n < 10<<10:
		return Bucket1_10KiB
	case n < 100<<10:
		return Bucket10_100KiB
	case n < 1<<20:
		return Bucket100KiB_1MiB
	case n < 10<<20:
		return Bucket1_10MiB
	case n < 100<<20:
		return Bucket10_100MiB
	case n < 1<<30:
		return Bucket100MiB_1GiB
	case n < 10<<30:
		return Bucket1_10GiB
	default:
		return Bucket10GiBPlus
	}
}

// Ext holds per-extension stats keyed by lowercased extension (dot-stripped,
// capped at last 8 ASCII chars). Empty key catches files without extension.
type Ext struct {
	Stats map[string]*ExtStat
}

// ExtStat is the per-extension accumulator entry.
type ExtStat struct {
	Ext   string // lowercased, dot-stripped, capped at last 8 ASCII chars; "" = no ext
	Count int64
	Bytes int64
}

// AddFile classifies a single regular file by basename. Caller must apply
// the full leaf-inclusion predicate first:
//
//	include iff Kind == KindFile && Leaf.Files > 0 &&
//	            (!opts.Shallow || Leaf.Parent.Depth == 0)
//
// See PHASE_3.md § 4.2.2 for the reducer hook that owns the predicate.
//
// AIDEV-NOTE: Lazy-init of e.Stats — the constructor contract is that
// New() or zero-value `&Ext{}` are both valid; AddFile allocates the map
// on first use. This avoids requiring callers to remember a separate
// constructor and prevents the "natural zero-value &Ext{} panics on first
// file" bug.
//
// AIDEV-NOTE: Extension extraction: lower → strip leading dot → truncate
// to the last 8 RUNES. ".tar.gz" → "gz" (filepath.Ext returns ".gz" —
// stdlib behavior, multi-segment exts collapse to the final segment).
// Last-8 is more discriminating than first-8 for synthetic names; the
// 8-rune cap matches SPEC § 6.6's "capped at 8 chars" while keeping all
// histogram keys valid UTF-8 (byte slicing would split multi-byte runes).
func (e *Ext) AddFile(basename string, bytes int64) {
	if e == nil {
		return
	}
	if e.Stats == nil {
		e.Stats = make(map[string]*ExtStat)
	}
	key := extKey(basename)
	s := e.Stats[key]
	if s == nil {
		s = &ExtStat{Ext: key}
		e.Stats[key] = s
	}
	s.Count++
	s.Bytes += bytes
}

// extKey extracts the bucket key for a file basename.
func extKey(basename string) string {
	ext := filepath.Ext(basename) // e.g. ".log" or ""
	if ext == "" {
		return ""
	}
	// Strip leading dot.
	ext = ext[1:]
	// A dotfile like ".bashrc" has filepath.Ext == ".bashrc" (the entire
	// basename) — treat as no extension.
	if basename == "."+ext {
		return ""
	}
	ext = strings.ToLower(ext)
	// Sanitize: strip ASCII control characters (< 0x20 and DEL=0x7f) so the
	// histogram key can be safely rendered into a single-line text block
	// without ANSI / newline injection. A pathological basename like
	// `x.\x1b[31m` would otherwise inject color codes into stderr/stdout.
	// JSON output is already safe (encoding/json escapes controls) but the
	// text renderer prints the key verbatim.
	ext = stripControl(ext)
	// Truncate to last 8 RUNES (suffix is more discriminating than prefix).
	// Rune-based — byte-slicing here would split multibyte UTF-8 sequences
	// (e.g. `.ébbbbbbb` is 8 runes but 9 bytes; a byte slice would land
	// inside the `é` continuation byte and corrupt the histogram key).
	if r := []rune(ext); len(r) > 8 {
		ext = string(r[len(r)-8:])
	}
	return ext
}

// stripControl drops ASCII control characters from s. Multi-byte
// non-printables are NOT touched (locale-specific; keeping them preserves
// Unicode-aware ext keys per TestExtKeyMultibyteSafe). Only ASCII control
// bytes are excised — those are the injection vector for terminal escape
// sequences (ESC=0x1b) and forged-row newlines (0x0a/0x0d).
func stripControl(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// FanoutBucket is the Phase 3 4-bucket fanout split. SPEC § 9.3's worked
// example shows the ≥100 "trouble spot" bucket explicitly; Phase 3
// contracts the surrounding 0/1-9/10-99 buckets to give the histogram
// useful detail at low fanouts.
type FanoutBucket int

// Fanout buckets (PHASE_3.md § 1).
const (
	Fanout0       FanoutBucket = iota // exactly 0 (empty dir)
	Fanout1_9                         // 1..9
	Fanout10_99                       // 10..99
	Fanout100Plus                     // >=100
	NumFanoutBuckets
)

// FanoutBucketNames maps each bucket to renderer + JSON labels. JSON keys
// are ASCII for portability (PHASE_3.md § 4.7).
var FanoutBucketNames = [NumFanoutBuckets]struct{ Text, JSON string }{
	Fanout0:       {"0", "0"},
	Fanout1_9:     {"1–9", "1-9"},
	Fanout10_99:   {"10–99", "10-99"},
	Fanout100Plus: {"≥100", "100+"},
}

// Tree holds counts by directory depth and by child-count bucket.
type Tree struct {
	DepthCounts   [64]int64
	FanoutBuckets [NumFanoutBuckets]int64
}

// AddDir records a single directory's depth + fanout. Caller must
// pre-filter: only Phase-B.1 owner dirs reach AddDir under default dedup;
// every sighting reaches AddDir under -l (PHASE_3.md § 4.2.3).
//
// AIDEV-NOTE: Depth is clamped to [0, 63]; fanout is bucketed via
// fanoutBucket. The tree histogram describes the walked directory shape
// and is NOT shallow-gated (shallow is a leaf-rendering policy, not a
// tree-shape policy — PHASE_3.md § 1).
func (t *Tree) AddDir(depth int, fanout int) {
	if t == nil {
		return
	}
	if depth < 0 {
		depth = 0
	}
	if depth > 63 {
		depth = 63
	}
	t.DepthCounts[depth]++
	t.FanoutBuckets[fanoutBucket(fanout)]++
}

func fanoutBucket(n int) FanoutBucket {
	switch {
	case n <= 0:
		return Fanout0
	case n < 10:
		return Fanout1_9
	case n < 100:
		return Fanout10_99
	default:
		return Fanout100Plus
	}
}

// Set carries the enabled histograms. Nil fields = disabled. The CLI
// constructs it once per run from --histo flag values; the reducer reads
// the field set during Phase B.
type Set struct {
	Size *Size
	Ext  *Ext
	Tree *Tree
}

// Enabled returns the set of histogram IDs that are non-nil (used by the
// renderer to decide which blocks to emit, and by the JSON renderer to
// populate the histograms field). Stable order: size, ext, tree.
func (s *Set) Enabled() []string {
	if s == nil {
		return nil
	}
	var out []string
	if s.Size != nil {
		out = append(out, "size")
	}
	if s.Ext != nil {
		out = append(out, "ext")
	}
	if s.Tree != nil {
		out = append(out, "tree")
	}
	return out
}
