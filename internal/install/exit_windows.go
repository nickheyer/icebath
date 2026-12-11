//go:build windows

package install

import (
	"context"
	"errors"

	"golang.org/x/sys/windows"
)

// awaitExit waits until the process pid exits or ctx ends, and reports whether it exited. It waits on the process handle together with
// an event that the end of ctx signals.
func awaitExit(ctx context.Context, pid int) bool {
	process, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return true
	}
	if err != nil {
		return awaitPolled(ctx, pid)
	}
	defer windows.CloseHandle(process)
	ended, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return awaitPolled(ctx, pid)
	}
	defer windows.CloseHandle(ended)
	signaled := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		windows.SetEvent(ended)
		close(signaled)
	})
	// The event is closed only once the end of ctx can no longer signal it.
	defer func() {
		if !stop() {
			<-signaled
		}
	}()
	event, err := windows.WaitForMultipleObjects([]windows.Handle{process, ended}, false, windows.INFINITE)
	return err == nil && event == windows.WAIT_OBJECT_0
}
