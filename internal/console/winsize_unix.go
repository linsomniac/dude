//go:build unix

package console

import (
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// termWidth returns the column count of w if w is an *os.File pointing
// at a terminal; otherwise 0. The TIOCGWINSZ ioctl is available across
// linux/darwin/*bsd in golang.org/x/sys/unix; for non-terminal fds
// (pipes, files) the ioctl fails with ENOTTY and we report unknown so
// SetProgress skips truncation. Used to fit the progress line to
// terminal width and avoid wrap-staircase artifacts.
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
