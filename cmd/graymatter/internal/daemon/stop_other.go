//go:build !linux && !darwin && !dragonfly && !freebsd && !netbsd && !openbsd && !windows

package daemon

import (
	"errors"
	"fmt"
	"os"
	"runtime"
)

// No portable refusal error is known here. Other dial failures stay explicit.
var errConnectionRefused error

func watchProcess(int) (processWatch, error) {
	return processWatch{}, fmt.Errorf("observing daemon process exit on %s: %w", runtime.GOOS, errors.ErrUnsupported)
}

func tryStoreLock(*os.File) error {
	return fmt.Errorf("checking the store lock on %s: %w", runtime.GOOS, errors.ErrUnsupported)
}
