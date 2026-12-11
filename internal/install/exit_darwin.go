//go:build darwin

package install

import (
	"context"
	"errors"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// awaitExit waits until the process pid exits or ctx ends, and reports whether it exited. It waits on a kernel queue that reports the
// exit, through the runtime's poller.
func awaitExit(ctx context.Context, pid int) bool {
	queue, err := unix.Kqueue()
	if err != nil {
		return awaitPolled(ctx, pid)
	}
	var change unix.Kevent_t
	unix.SetKevent(&change, pid, unix.EVFILT_PROC, unix.EV_ADD|unix.EV_ONESHOT)
	change.Fflags = unix.NOTE_EXIT
	if _, err := unix.Kevent(queue, []unix.Kevent_t{change}, nil, nil); err != nil {
		unix.Close(queue)
		if errors.Is(err, unix.ESRCH) {
			return true
		}
		return awaitPolled(ctx, pid)
	}
	if err := unix.SetNonblock(queue, true); err != nil {
		unix.Close(queue)
		return awaitPolled(ctx, pid)
	}
	file := os.NewFile(uintptr(queue), "kqueue")
	defer file.Close()
	conn, err := file.SyscallConn()
	if err != nil || file.SetReadDeadline(time.Time{}) != nil {
		return awaitPolled(ctx, pid)
	}
	stop := context.AfterFunc(ctx, func() { file.SetReadDeadline(time.Now()) })
	defer stop()
	events := make([]unix.Kevent_t, 1)
	err = conn.Read(func(fd uintptr) bool {
		count, _ := unix.Kevent(int(fd), nil, events, &unix.Timespec{})
		return count > 0
	})
	switch {
	case err == nil:
		return true
	case errors.Is(err, os.ErrDeadlineExceeded):
		return false
	}
	return awaitPolled(ctx, pid)
}
