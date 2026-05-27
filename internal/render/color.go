// Color rendering for the flat output's SIZE column. Phase 2's
// --color flag controls auto/always/never. SPEC § 13 says piped output
// is normally ANSI-free; PHASE_2.md § 4.9 documents the explicit
// `--color=always` deviation that forces color even into a pipe
// (matches GNU `ls --color=always`).
package render

import (
	"fmt"
	"os"
)

// ColorMode selects the SIZE-column ANSI policy.
type ColorMode int

const (
	// ColorAuto follows stdoutIsTTY: color when stdout is a TTY, plain
	// when piped. The default.
	ColorAuto ColorMode = iota
	// ColorAlways forces ANSI even into a pipe — explicit
	// `--color=always` deviation from SPEC § 13 (PHASE_2.md § 4.9).
	ColorAlways
	// ColorNever disables ANSI unconditionally.
	ColorNever
)

// ParseColorMode parses the `--color=...` value. Returns an error for
// anything not in {auto,always,never}; callers should print + exit 1.
//
// AIDEV-NOTE: cobra's default value supplies "auto" when the flag is
// omitted; we deliberately do NOT accept "" here — an explicit
// --color= (empty value) is a user error, not a request for default
// (parallels --sort's behavior; PHASE_2.md § 4.9 / codex M2 finding).
func ParseColorMode(s string) (ColorMode, error) {
	switch s {
	case "auto":
		return ColorAuto, nil
	case "always":
		return ColorAlways, nil
	case "never":
		return ColorNever, nil
	default:
		return ColorAuto, fmt.Errorf("invalid --color=%q (want: auto|always|never)", s)
	}
}

// shouldColor decides whether the renderer should emit ANSI codes.
// stdoutIsTTY is captured by the CLI via (*os.File).Stat() and
// os.ModeCharDevice (stdlib only — no isatty dep).
func (m ColorMode) shouldColor(stdoutIsTTY bool) bool {
	switch m {
	case ColorAlways:
		return true
	case ColorNever:
		return false
	default:
		return stdoutIsTTY
	}
}

// colorize wraps s in ANSI cyan if enabled AND n != 0. Zero-byte rows
// stay default-color so they're visually deemphasized.
//
// AIDEV-NOTE: input is the ALREADY-formatted size string (from
// units.FormatMode) — wrapping the formatted text preserves --si and
// --bytes semantics. Callers MUST format first, then colorize
// (PHASE_2.md § 4.9 codex M2 finding 5).
func colorize(enabled bool, n int64, s string) string {
	if !enabled || n == 0 {
		return s
	}
	return "\x1b[36m" + s + "\x1b[0m"
}

// StdoutIsTerminal is the stdlib-only TTY check the CLI uses for
// stdoutIsTTY. (*os.File).Stat() + os.ModeCharDevice avoids any
// external dependency (no golang.org/x/term, no mattn/go-isatty).
func StdoutIsTerminal() bool {
	return isTerminal(os.Stdout)
}

// StderrIsTerminal is the parallel check for stderr (used by the
// progress UI in M9).
func StderrIsTerminal() bool {
	return isTerminal(os.Stderr)
}

func isTerminal(f *os.File) bool {
	if f == nil {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}
