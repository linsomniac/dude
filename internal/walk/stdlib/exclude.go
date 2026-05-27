// Exclude patterns for the Phase 2 --exclude flag (PHASE_2.md § 4.3,
// SPEC § 5). Compiled once at CLI parse time; the walker calls Match for
// every entry in its per-job filter pipeline (PHASE_2.md § 4.2.4 step 3).
package stdlib

import (
	"fmt"

	"github.com/bmatcuk/doublestar/v4"
)

// CompiledExclude wraps a validated list of doublestar patterns.
// Compilation in CompileExclude runs ValidatePattern per pattern up
// front; Match is the hot path.
//
// AIDEV-NOTE: dude's --exclude is more permissive than du's: both the
// basename AND the entry's root-relative path are tested against each
// pattern. Users who want strict basename semantics use a leading **/.
type CompiledExclude struct {
	patterns []string
}

// CompileExclude validates each pattern and returns an opaque matcher.
// Returns an error on the first invalid pattern; callers should print
// the message and exit 1 (matches PHASE_2.md § 4.10).
func CompileExclude(patterns []string) (*CompiledExclude, error) {
	for _, p := range patterns {
		if !doublestar.ValidatePattern(p) {
			return nil, fmt.Errorf("invalid --exclude pattern: %q", p)
		}
	}
	if len(patterns) == 0 {
		return nil, nil
	}
	out := make([]string, len(patterns))
	copy(out, patterns)
	return &CompiledExclude{patterns: out}, nil
}

// Match returns true if the entry's basename OR its root-relative path
// matches any compiled pattern. A nil receiver matches nothing.
//
// `relPath` is the entry's path relative to the walked root operand
// (e.g. "build/cache/x.tmp"); empty for entries at the operand itself
// (which dude does not exclude — matches du --exclude semantics).
// `basename` is the entry name (e.g. "x.tmp").
func (c *CompiledExclude) Match(relPath, basename string) bool {
	if c == nil {
		return false
	}
	for _, p := range c.patterns {
		if matched, _ := doublestar.PathMatch(p, basename); matched {
			return true
		}
		if relPath != "" {
			if matched, _ := doublestar.PathMatch(p, relPath); matched {
				return true
			}
		}
	}
	return false
}
