//go:build unix

package daemon

import (
	"fmt"
	"os"
	"syscall"
)

func checkOpenRecordLinks(f *os.File, info os.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Nlink != 1 {
		return fmt.Errorf("opening record %s must have a single link", f.Name())
	}
	return nil
}

func openRecordReader(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}
