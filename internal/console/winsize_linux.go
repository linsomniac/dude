//go:build linux

package console

import (
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// termWidth returns the column count of w if w is an *os.File pointing
// at a terminal; otherwise 0. Used by SetProgress to truncate the
// progress line and avoid terminal-wrap staircase artifacts (M-progress
// fix).
func termWidth(w io.Writer) int {
	f, ok := w.(*os.File)
	if !ok || f == nil {
		return 0
	}
	ws, err := unix.IoctlGetWinsize(int(f.Fd()), unix.TIOCGWINSZ)
	if err != nil || ws == nil {
		return 0
	}
	return int(ws.Col)
}
