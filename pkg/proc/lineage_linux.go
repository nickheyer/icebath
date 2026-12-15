//go:build linux

package proc

import (
	"os"
	"strconv"
	"strings"
)

// parentOf returns the parent PID of pid, or false if the process no longer exists.
func parentOf(pid int) (int, bool) {
	fields := stat(pid)
	if len(fields) < 2 {
		return 0, false
	}
	parent, err := strconv.Atoi(fields[1])
	return parent, err == nil
}

// sessionLeader returns the session leader PID of pid when the session has a controlling terminal
// and the leader is alive on that same terminal.
func sessionLeader(pid int) (int, bool) {
	fields := stat(pid)
	if len(fields) < 5 {
		return 0, false
	}
	session, err := strconv.Atoi(fields[3])
	if err != nil || session <= 0 || fields[4] == "0" {
		return 0, false
	}
	leader := stat(session)
	if len(leader) < 5 || leader[3] != fields[3] || leader[4] != fields[4] {
		return 0, false
	}
	return session, true
}

// Cgroups returns the cgroup paths for pid (one per hierarchy), or nil if the process does not exist.
func Cgroups(pid int) []string {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cgroup")
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		if parts := strings.SplitN(line, ":", 3); len(parts) == 3 && parts[2] != "" {
			out = append(out, parts[2])
		}
	}
	return out
}

// Born returns the start time of pid in clock ticks since boot, or false if the process does not exist.
func Born(pid int) (int64, bool) {
	fields := stat(pid)
	if len(fields) < 20 {
		return 0, false
	}
	started, err := strconv.ParseInt(fields[19], 10, 64)
	return started, err == nil
}
