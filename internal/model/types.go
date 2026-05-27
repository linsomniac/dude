package model

import (
	"os"
)

// EntryKind classifies a filesystem object as encountered by the walker.
type EntryKind uint8

const (
	KindFile EntryKind = iota
	KindDir
	KindSymlink
	KindSpecial
)

// Entry is one file/symlink/special child of a walked directory. Subdirs are
// not emitted as Entry — they spawn new DirBatch values via DirJob recursion.
// (SPEC § 8.)
type Entry struct {
	Name  string // basename
	Kind  EntryKind
	Dev   uint64
	Ino   uint64
	Nlink uint32 // informational; not used to gate dedup
	Mode  os.FileMode
	// Bytes is the accounted bytes in the configured mode (SPEC § 3.1,
	// set by the walker per § 6.2 step 3):
	//   regular file: st_blocks*512 (disk) | st_size  (apparent)
	//   symlink:      st_blocks*512        | st_size of target path
	//   special:      st_blocks*512        | 0
	Bytes int64
}

// DevIno is a (device, inode) pair used as the dedup key for both leaf inodes
// (regular files / symlinks / specials) and directory inodes. (SPEC § 8.)
type DevIno struct {
	Dev uint64
	Ino uint64
}

// ErrCounts is the typed error breakdown carried on every DirBatch and
// aggregated by the reducer into the per-run totals reported in the footer
// and in JSON `totals.{skipped_unreadable, other_errors}` (SPEC § 6.9, § 8,
// § 9.4, § 10).
type ErrCounts struct {
	// PermDenied is EACCES / EPERM on open or metadata stat.
	PermDenied int
	// NotFound is ENOENT due to a deletion race during walk (surfaced under
	// --verbose as "disappeared").
	NotFound int
	// Other is any other I/O error from open / readdir / lstat (surfaced as
	// "· N other errors (use --verbose)" in the footer).
	Other int
}

// DirBatch is one chunk of a directory's contents emitted by the walker on the
// sink channel. (SPEC § 8.)
//
// AIDEV-NOTE: ErrUnreadable does NOT imply Entries == nil. A 4096-cap split
// big-dir can flush several Continued: true batches before a mid-readdir
// EACCES sets ErrUnreadable on the final Continued: false batch. Reducer
// consumers must consult Errs as the authoritative count, not derive it from
// ErrUnreadable.
type DirBatch struct {
	DirPath string
	DirDev  uint64
	DirIno  uint64 // for -L cycle detection
	// DirBytes is the self-bytes of the directory in the configured mode:
	//   disk:     st_blocks*512 of the directory inode
	//   apparent: 0   (matches `du --apparent-size`, SPEC § 3.1)
	DirBytes int64
	Depth    int // 0 = root
	RootIdx  int
	// Entries holds file/symlink/special children (NOT subdirs); ≤4096 per
	// batch. For a Continued: true batch, this is one of the 4096-entry
	// chunks. For a Continued: false batch, this is the unflushed tail (may
	// be nil if the dir was empty, exact-4096, or readdir-failed mid-stream).
	Entries []Entry
	// SubdirCount is the total subdir count, set only on the Continued:
	// false batch.
	SubdirCount int
	// Continued is true for non-final chunks of a split big dir (SPEC § 6.2
	// step 4).
	Continued bool
	// Errs is the accumulated error count for this batch's processing window
	// (i.e. since the previous batch for this dir, or since open).
	Errs ErrCounts
	// ErrUnreadable is true when EACCES/EPERM caused readdir to refuse this
	// dir (SPEC § 6.2 step 1 for never-opened, step 5b for mid-stream).
	ErrUnreadable bool
}

func (DirBatch) isReducerInput() {}

// RootSpec captures the post-stat metadata for one root operand (SPEC § 6.3).
// Populated by the CLI before WalkRoot or RootEntry dispatch.
type RootSpec struct {
	Path   string
	Idx    int    // command-line position
	Dev    uint64 // statted by CLI before invocation (used by -x)
	Ino    uint64
	Blocks int64 // disk-mode bytes of the root itself
	Size   int64 // apparent-mode bytes of the root itself
	Kind   EntryKind
}

// RootEntry is the reducer input emitted by the CLI for a non-directory root
// operand (file / symlink-not-followed / special). The reducer creates a
// synthetic root DirNode for it and folds it into the run alongside the
// DirBatch stream from real directory walks. (SPEC § 6.3, § 6.5.)
type RootEntry struct {
	Spec RootSpec
}

func (RootEntry) isReducerInput() {}

// ReducerInput is the sealed interface accepted by the reducer's sink
// channel: DirBatch from the walker, RootEntry from the CLI for non-directory
// roots (SPEC § 6.3, § 6.5).
type ReducerInput interface {
	isReducerInput()
}

// Glob is a placeholder for --exclude pattern matching. Phase 1 doesn't wire
// --exclude; the type exists so WalkOptions.Exclude has the SPEC-declared
// shape. Concrete glob handling lands in Phase 2.
type Glob string

// ExcludeMatcher is the walker's interface for --exclude glob testing.
// internal/walk/stdlib.CompiledExclude satisfies it. The CLI compiles
// patterns once at parse time and passes the compiled matcher into the
// walker via WalkOptions.Excludes (PHASE_2.md § 4.1 / § 4.3).
//
// AIDEV-NOTE: defined here so internal/model carries no doublestar
// dependency — the matcher's concrete implementation lives in stdlib.
type ExcludeMatcher interface {
	Match(relPath, basename string) bool
}

// WalkOptions configures a Walker invocation (SPEC § 6.3).
//
// AIDEV-NOTE: CountLinks intentionally lives on the reducer (not here) — it's
// a dedup decision, not a walker concern. The walker always emits raw entries
// regardless of -l.
type WalkOptions struct {
	Workers        int
	FollowSymlinks bool // -L
	OneFS          bool // -x
	Exclude        []Glob
	// Excludes is the compiled --exclude matcher. nil = no exclusion.
	Excludes     ExcludeMatcher
	ApparentSize bool
}

// DirJob is a unit of work on the coordinator queue: one directory to open,
// enumerate, and emit. (SPEC § 8.)
type DirJob struct {
	Path string
	// RelPath is this directory's path relative to the root operand. Used
	// solely for --exclude pattern matching (PHASE_2.md § 4.2.1). Empty
	// for the root operand itself; for descendants, set at push time as
	// filepath.Join(parent.RelPath, childName).
	RelPath string
	Dev     uint64
	Ino     uint64
	// Blocks is pre-statted from the parent's enumeration; used if our own
	// readdir fails so the dir's row still has a self-bytes value.
	Blocks  int64
	Size    int64
	Depth   int
	RootIdx int
	// Ancestors is an immutable snapshot of ancestor (dev,ino) pairs on the
	// recursion path. Phase 1 records but doesn't consume it (used by -L
	// cycle detection in later phases).
	Ancestors []DevIno
}

// LeafResult is the reducer-owned per-entry record built in Phase A and
// finalized in Phase B (SPEC § 6.5).
type LeafResult struct {
	Name     string // basename
	FullPath string // full normalized path; used for lexical comparison in Phase B
	Kind     EntryKind
	Dev      uint64
	Ino      uint64
	// Bytes is set by Phase B (0 for deduped-losers; full bytes for the
	// owner, or every sighting under -l).
	Bytes int64
	// Files is 0 (deduped-loser) or 1 (owner / -l sighting).
	Files  int64
	Parent *DirNode // back-pointer so Phase B can update parent.OwnBytes
}

// DirNode is the reducer-owned per-directory record (SPEC § 6.5). Identity is
// (RootIdx, Path); overlapping roots produce separate trees.
//
// AIDEV-NOTE: no locks. Only the reducer goroutine touches DirNode.
type DirNode struct {
	Path    string
	RootIdx int // identity is (RootIdx, Path) — overlapping roots get separate trees
	// Depth is the distance from the operand root (0 = root, 1 = direct
	// child, etc.). Populated by the reducer at Phase A creation time
	// from DirBatch.Depth (Phase 3 addition for --tree rendering and the
	// shallow histogram leaf-gate; PHASE_3.md § 4.2.3).
	Depth  int
	Parent *DirNode
	// SelfBytes is the directory inode's own blocks (or 0 for file/symlink
	// roots, or 0 in apparent-size mode).
	SelfBytes int64
	// OwnBytes is 0 during Phase A; Phase B.1 adds SelfBytes for the owner;
	// Phase B.2 adds attributed leaf bytes.
	OwnBytes int64
	// OwnFiles is the direct-child leaf count after Phase B.
	OwnFiles int64
	// Bytes is OwnBytes + sum(Children.Bytes) after Phase C rollup.
	Bytes    int64
	Files    int64
	Dev      uint64
	Children []*DirNode
	// Leaves are direct-child leaf entries kept for rendering; depth-bounded
	// (see SPEC § 6.5 Leaf retention).
	Leaves []*LeafResult
}

// LeafSighting records one (RootIdx, leaf) pair seen for a leaf inode; the
// reducer collects sightings during Phase A and picks an owner during Phase
// B.2 by lex-(FullPath, RootIdx) argmin. (SPEC § 6.4.)
type LeafSighting struct {
	Leaf    *LeafResult
	RootIdx int
}

// LeafInodeRec aggregates leaf sightings keyed by DevIno. Phase B.2 picks the
// owner among Sightings; Phase A records Bytes on first sighting. (SPEC § 6.4.)
type LeafInodeRec struct {
	Bytes     int64 // accounted bytes (disk or apparent, per opts)
	Sightings []LeafSighting
}

// DirSighting records one (RootIdx, DirNode) pair seen for a directory inode.
// (SPEC § 6.4.)
type DirSighting struct {
	Node    *DirNode
	RootIdx int
}

// DirInodeRec aggregates dir-inode sightings. Phase B.1 picks the owner;
// Phase A records SelfBytes on first sighting. (SPEC § 6.4.)
type DirInodeRec struct {
	SelfBytes int64
	Sightings []DirSighting
}
