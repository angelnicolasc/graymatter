//go:build windows

package procidentity

import (
	"fmt"
	"math"

	"golang.org/x/sys/windows"
)

func Inspect(pid int) (Info, error) {
	processID, err := WindowsPID(pid)
	if err != nil {
		return Info{}, err
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, processID)
	if err != nil {
		return Info{}, fmt.Errorf("open process %d: %w", pid, err)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	started, err := StartedFromHandle(pid, h, windows.GetProcessTimes)
	if err != nil {
		return Info{}, err
	}
	status, err := windows.WaitForSingleObject(h, 0)
	if err != nil {
		return Info{}, err
	}
	return Info{Started: started, Live: status == uint32(windows.WAIT_TIMEOUT)}, nil
}

type GetProcessTimesFunc func(windows.Handle, *windows.Filetime, *windows.Filetime, *windows.Filetime, *windows.Filetime) error

func StartedFromHandle(pid int, h windows.Handle, getTimes GetProcessTimesFunc) (int64, error) {
	var created, exited, kernel, user windows.Filetime
	if err := getTimes(h, &created, &exited, &kernel, &user); err != nil {
		return 0, fmt.Errorf("get process %d times: %w", pid, err)
	}
	raw := uint64(created.HighDateTime)<<32 | uint64(created.LowDateTime)
	if raw > math.MaxInt64 {
		return 0, fmt.Errorf("process %d start time exceeds int64", pid)
	}
	started := int64(raw)
	if started <= 0 {
		return 0, fmt.Errorf("process %d has invalid start time %d", pid, started)
	}
	return started, nil
}

func WindowsPID(pid int) (uint32, error) {
	if pid <= 0 {
		return 0, fmt.Errorf("invalid PID %d", pid)
	}
	if uint64(pid) > math.MaxUint32 {
		return 0, fmt.Errorf("PID %d exceeds the Windows process ID range", pid)
	}
	return uint32(pid), nil
}
