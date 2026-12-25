//go:build !(darwin || dragonfly || freebsd || illumos || linux || netbsd || openbsd || windows)

package datadir

import (
	"errors"
	"os"
)

func lockFile(*os.File) error {
	return errors.ErrUnsupported
}
