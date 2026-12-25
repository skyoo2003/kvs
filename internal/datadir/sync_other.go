//go:build !windows

package datadir

import "os"

func openDirToSync(dir string) (*os.File, error) {
	//nolint:gosec // The path is the data directory the operator named; that is the feature.
	return os.Open(dir)
}
