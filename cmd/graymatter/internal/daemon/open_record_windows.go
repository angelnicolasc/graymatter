//go:build windows

package daemon

import (
	"fmt"
	"golang.org/x/sys/windows"
	"os"
)

func checkOpenRecordLinks(f *os.File, _ os.FileInfo) error {
	var st windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &st); err != nil {
		return err
	}
	if st.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || st.NumberOfLinks != 1 {
		return fmt.Errorf("opening record %s must be a regular file with a single link", f.Name())
	}
	return nil
}

func openRecordReader(path string) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}
