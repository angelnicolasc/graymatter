//go:build !unix && !windows

package daemon

import (
	"errors"
	"os"
)

func checkOpenRecordLinks(*os.File, os.FileInfo) error { return errors.ErrUnsupported }

func openRecordReader(path string) (*os.File, error) { return os.Open(path) }
