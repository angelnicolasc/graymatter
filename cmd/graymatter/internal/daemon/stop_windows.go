package daemon

import (
	"errors"
	"fmt"
	"math"
	"os"

	bolt "go.etcd.io/bbolt"
	"golang.org/x/sys/windows"
)

const errConnectionRefused = windows.WSAECONNREFUSED

func tryStoreLock(file *os.File) error {
	// bbolt locks a single byte at offset 0xffffffffffffffff on Windows.
	offset := windows.Overlapped{Offset: math.MaxUint32, OffsetHigh: math.MaxUint32}
	err := windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &offset)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return bolt.ErrTimeout
	}
	return err
}

func watchProcess(pid int) (processWatch, error) {
	if pid <= 0 || uint64(pid) > math.MaxUint32 {
		return processWatch{}, fmt.Errorf("invalid process ID %d", pid)
	}
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return processWatch{}, os.ErrProcessDone
		}
		return processWatch{}, err
	}
	exited := func() (bool, error) {
		state, err := windows.WaitForSingleObject(handle, 0)
		if err != nil {
			return false, err
		}
		switch state {
		case windows.WAIT_OBJECT_0:
			return true, nil
		case uint32(windows.WAIT_TIMEOUT):
			return false, nil
		default:
			return false, fmt.Errorf("unexpected wait result %d for PID %d", state, pid)
		}
	}
	return processWatch{exited: exited, close: func() error { return windows.CloseHandle(handle) }}, nil
}
