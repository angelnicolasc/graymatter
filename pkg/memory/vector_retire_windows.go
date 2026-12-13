//go:build windows

package memory

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

func (p *vectorTrashPurge) remove(parent *os.File, name string, top bool) error {
	objectName, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return err
	}
	attrs := windows.OBJECT_ATTRIBUTES{RootDirectory: windows.Handle(parent.Fd()), ObjectName: objectName}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	var h windows.Handle
	var status windows.IO_STATUS_BLOCK
	// Keep this entry in its parent while it is enumerated. OPEN_REPARSE_POINT
	// opens the entry itself, even if it was replaced after the parent listing.
	err = windows.NtCreateFile(&h, windows.DELETE|windows.FILE_LIST_DIRECTORY|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
		&attrs, &status, nil, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.FILE_OPEN,
		windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	runtime.KeepAlive(parent)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(h), filepath.Join(parent.Name(), name))
	defer file.Close()

	var info struct{ Attributes, Tag uint32 }
	if err := windows.GetFileInformationByHandleEx(h, windows.FileAttributeTagInfo, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		return err
	}
	isDir := info.Attributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0
	if info.Attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		// A name surrogate redirects lookup to a different named object.
		// Other tags may represent ordinary directories (e.g. cloud files);
		// opening children relative to this handle preserves confinement.
		const nameSurrogate = 0x20000000
		if info.Tag&nameSurrogate != 0 {
			isDir = false
		}
	}
	if top && !isDir {
		return errors.New("not a plain directory")
	}
	if isDir {
		if err := p.children(file, false); err != nil {
			return err
		}
	}
	if err := p.ctx.Err(); err != nil {
		return err
	}
	// Set disposition on the handle opened above. Deletion takes effect on
	// close, and never resolves the directory entry a second time.
	var remove byte = 1
	return windows.SetFileInformationByHandle(h, windows.FileDispositionInfo, &remove, 1)
}
