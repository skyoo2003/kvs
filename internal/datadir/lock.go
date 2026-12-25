package datadir

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
)

// lockName is the file whose lock says a process is using the directory. It is a file of its own because
// the log is replaced by a new file whenever it is rewritten, and a lock stays with the old one. The
// file is left behind on purpose: only the lock on it counts, and that ends with the process.
const lockName = "lock"

// ErrLocked is what Lock returns, wrapped, for a directory somebody else is using.
var ErrLocked = errors.New("data directory is in use")

// Lock makes the caller the only user of dir, creating it if needed, until the returned Closer is closed
// or the process ends, however it ends. Take it before reading anything: opening a directory rewrites
// the log, and whoever had it open would go on writing to a file that no longer has a name.
func Lock(dir string) (io.Closer, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}

	//nolint:gosec // The path is the data directory the operator named; that is the feature.
	file, err := os.OpenFile(filepath.Join(dir, lockName), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open data dir lock: %w", err)
	}

	switch err := lockFile(file); {
	case errors.Is(err, errors.ErrUnsupported):
		// Refusing would shut out a platform or a filesystem that has always worked.
		log.Printf("kvs: %s cannot be locked here, so nothing stops a second process from using it: %v", dir, err)
	case err != nil:
		_ = file.Close()

		return nil, fmt.Errorf("lock %s: %w", dir, err)
	}

	return file, nil
}
