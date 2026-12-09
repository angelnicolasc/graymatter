//go:build windows

package memory

import "golang.org/x/sys/windows"

// diskFreeBytes returns the bytes available to the calling user on the volume
// that holds dir. GetDiskFreeSpaceExW accepts any directory on the volume, and
// its lpFreeBytesAvailableToCaller honors per-user quotas.
func diskFreeBytes(dir string) (uint64, error) {
	path, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	var available, total, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(path, &available, &total, &totalFree); err != nil {
		return 0, err
	}
	return available, nil
}
