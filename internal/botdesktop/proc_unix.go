//go:build !windows

package botdesktop

import (
	"errors"
	"os"
	"os/signal"
	"syscall"
)

func pgid(pid int) (int, error) { return syscall.Getpgid(pid) }

func sessionAttr() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setsid: true} }

const sigterm = syscall.SIGTERM

func root() bool { return os.Geteuid() == 0 }

// reap waits for the launcher process to end and reaps it, in a goroutine Close ends and waits for. Every child that ends wakes it to
// check the launcher without blocking, since a blocking wait could not end at Close. A launcher still running at Close outlives this
// process, and the system reaps it once this process exits. After Close no reaper starts, and the launcher never reads as ended.
func (d *Desktop) reap(process *os.Process) *reaper {
	r := &reaper{exited: make(chan struct{}), code: -1}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return r
	}
	ctx, pid := d.life, process.Pid
	ended := make(chan os.Signal, 1)
	// Registered before the first check, so a launcher that ends in between still wakes the reaper.
	signal.Notify(ended, syscall.SIGCHLD)
	d.group.Go(func() {
		defer signal.Stop(ended)
		defer process.Release()
		for {
			var status syscall.WaitStatus
			got, err := syscall.Wait4(pid, &status, syscall.WNOHANG, nil)
			switch {
			case errors.Is(err, syscall.EINTR):
				continue
			case err != nil:
				// Nothing is left to reap, so the launcher ended and its status is gone.
				close(r.exited)
				return
			case got == pid:
				r.code = status.ExitStatus()
				close(r.exited)
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-ended:
			}
		}
	})
	return r
}
