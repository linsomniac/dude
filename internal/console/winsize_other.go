//go:build !unix

package console

import (
	"io"
	"os"
	"strconv"
)

// termWidth on non-unix platforms (windows + anything exotic) reads
// $COLUMNS as a best-effort fallback. Returns 0 (unknown → no
// truncation) when unset or unparseable. Windows in particular would
// need GetConsoleScreenBufferInfo via syscall for accurate sizing;
// progress on windows is opt-in via --progress=always and the user can
// export $COLUMNS to opt in.
func termWidth(w io.Writer) int {
	_ = w
	if s := os.Getenv("COLUMNS"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			return n
		}
	}
	return 0
}
