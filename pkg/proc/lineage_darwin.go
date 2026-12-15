//go:build darwin

package proc

import "golang.org/x/sys/unix"

// noTerminal is the tty device number reported by macOS when a process has no controlling terminal.
const noTerminal = -1

// parentOf returns the parent PID of pid, or false if the process does not exist.
func parentOf(pid int) (int, bool) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(info.Proc.P_pid) != pid {
		return 0, false
	}
	return int(info.Eproc.Ppid), true
}

// sessionLeader returns the session leader PID of pid when the session has a controlling terminal
// and the leader is alive on that same terminal.
func sessionLeader(pid int) (int, bool) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(info.Proc.P_pid) != pid || info.Eproc.Tdev == noTerminal {
		return 0, false
	}
	session, err := unix.Getsid(pid)
	if err != nil || session <= 0 {
		return 0, false
	}
	leader, err := unix.SysctlKinfoProc("kern.proc.pid", session)
	if err != nil || int(leader.Proc.P_pid) != session || leader.Eproc.Tdev != info.Eproc.Tdev {
		return 0, false
	}
	return session, true
}

// Cgroups returns nil on macOS.
func Cgroups(int) []string {
	return nil
}

// Born returns the start time of pid in microseconds since the Unix epoch, or false if unavailable.
func Born(pid int) (int64, bool) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(info.Proc.P_pid) != pid {
		return 0, false
	}
	return int64(info.Proc.P_starttime.Sec)*1_000_000 + int64(info.Proc.P_starttime.Usec), true
}
