package stdlib

import (
	"io/fs"
	"os"
)

// dirSource is the small test seam that lets walker_test inject deterministic
// open / readdir / lstat errors at chosen offsets. Production uses osDirSource;
// tests substitute a fake implementation. (PHASE_1.md § 4.11 fault-injection
// note; SPEC § 6.2 step 1/3/5 error classification.)
type dirSource interface {
	Open(path string) (dirHandle, error)
	Lstat(path string) (fs.FileInfo, error)
}

// dirHandle abstracts over the parts of *os.File the walker actually uses.
type dirHandle interface {
	// ReadDir returns up to n DirEntry values; on end-of-stream it returns
	// io.EOF (possibly with a non-empty slice). On error mid-readdir it
	// returns a non-EOF error.
	ReadDir(n int) ([]os.DirEntry, error)
	Close() error
}

// osDirSource is the production wiring: real filesystem syscalls.
type osDirSource struct{}

func (osDirSource) Open(path string) (dirHandle, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	return f, nil
}

func (osDirSource) Lstat(path string) (fs.FileInfo, error) {
	return os.Lstat(path)
}
