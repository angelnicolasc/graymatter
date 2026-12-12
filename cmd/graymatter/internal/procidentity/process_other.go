//go:build !darwin && !linux && !windows

package procidentity

import (
	"errors"
	"fmt"
	"runtime"
)

func Inspect(pid int) (Info, error) {
	return Info{}, fmt.Errorf("process identity is unsupported on %s: %w", runtime.GOOS, errors.ErrUnsupported)
}
