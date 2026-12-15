package proc

import (
	"errors"

	"golang.org/x/sys/unix"
)

// awaitExit blocks until pid exits without reaping it (WNOWAIT), keeping its PID/PGID reserved
// until the caller calls cmd.Wait. Returns true if waitid succeeded.
func awaitExit(pid int) bool {
	for {
		var info unix.Siginfo
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if !errors.Is(err, unix.EINTR) {
			return err == nil
		}
	}
}
