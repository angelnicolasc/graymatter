//go:build darwin || dragonfly || freebsd || netbsd || openbsd

package daemon

import (
	"os"

	"golang.org/x/sys/unix"
)

func watchProcess(pid int) (processWatch, error) {
	queue, err := unix.Kqueue()
	if err != nil {
		return processWatch{}, err
	}
	unix.CloseOnExec(queue)
	var change unix.Kevent_t
	unix.SetKevent(&change, pid, unix.EVFILT_PROC, unix.EV_ADD|unix.EV_ONESHOT)
	change.Fflags = unix.NOTE_EXIT
	if _, err := unix.Kevent(queue, []unix.Kevent_t{change}, nil, nil); err != nil {
		_ = unix.Close(queue)
		if err == unix.ESRCH {
			return processWatch{}, os.ErrProcessDone
		}
		return processWatch{}, err
	}
	exited := func() (bool, error) {
		var events [1]unix.Kevent_t
		n, err := unix.Kevent(queue, nil, events[:], &unix.Timespec{})
		if err == unix.EINTR {
			return false, nil
		}
		if err != nil || n == 0 {
			return false, err
		}
		if events[0].Flags&unix.EV_ERROR != 0 {
			return false, unix.Errno(events[0].Data)
		}
		return events[0].Fflags&unix.NOTE_EXIT != 0, nil
	}
	return processWatch{exited: exited, close: func() error { return unix.Close(queue) }}, nil
}
