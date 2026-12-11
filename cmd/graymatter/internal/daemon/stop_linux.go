package daemon

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"syscall"
)

func watchProcess(pid int) (processWatch, error) {
	// Keep the proc directory open so a recycled PID cannot redirect later
	// stat reads to its new process. A zombie has already released its files.
	proc, err := os.OpenRoot(fmt.Sprintf("/proc/%d", pid))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return processWatch{}, os.ErrProcessDone
		}
		return processWatch{}, err
	}
	exited := func() (bool, error) {
		stat, err := proc.ReadFile("stat")
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		end := bytes.LastIndexByte(stat, ')')
		if end < 0 || end+2 >= len(stat) || stat[end+1] != ' ' {
			return false, fmt.Errorf("invalid process state for PID %d", pid)
		}
		state := stat[end+2]
		return state == 'Z' || state == 'X' || state == 'x', nil
	}
	return processWatch{exited: exited, close: proc.Close}, nil
}
