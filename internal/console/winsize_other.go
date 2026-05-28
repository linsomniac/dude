//go:build !linux

package console

import (
	"io"
	"os"
	"strconv"
)

// termWidth returns the column count by reading $COLUMNS. Returns 0 if
// unset or unparseable — SetProgress then skips truncation. Non-Linux
// builds don't ship the ioctl path; SIGWINCH-driven resize won't update
// $COLUMNS without shell help, but the progress UI is opt-in best-effort
// on non-Linux anyway.
func termWidth(w io.Writer) int {
	_ = w // unused; signature mirrors winsize_linux.go for build parity
	if s := os.Getenv("COLUMNS"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			return n
		}
	}
	return 0
}
