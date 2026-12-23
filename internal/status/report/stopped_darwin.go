//go:build darwin

package report

import (
	"os"

	"golang.org/x/sys/unix"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// stoppedState is SSTOP in the kernel's process states: stopped by a signal or a debugger.
const stoppedState = 4

// stopped reports whether the process recorded as a lock holder is stopped by a signal or a debugger. The recorded start time (the
// microseconds pkg/fsx records on macOS) must match, so a reused PID is never taken for the holder; a record without one stays reserved
// rather than being guessed at.
func stopped(holder *fsx.Record) bool {
	if holder.Ticks == nil || holder.PID <= 0 || holder.PID == os.Getpid() {
		return false
	}
	info, err := unix.SysctlKinfoProc("kern.proc.pid", holder.PID)
	if err != nil || int(info.Proc.P_pid) != holder.PID || info.Proc.P_stat != stoppedState {
		return false
	}
	started := info.Proc.P_starttime
	return started.Sec*1_000_000+int64(started.Usec) == *holder.Ticks
}
