package install

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// The systemd unit that runs this process: systemd hands the process an INVOCATION_ID, and the last control group of the process ending
// in .service names the unit, under a user@ unit for a user's own service manager. Without one, the runit service that runs it
func supervisor() Supervisor {
	if os.Getenv("INVOCATION_ID") == "" {
		return runsv()
	}
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return Supervisor{}
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		groups := strings.Split(parts[2], "/")
		user := strings.Contains(parts[2], "/user@")
		for i := len(groups) - 1; i >= 0; i-- {
			unit := groups[i]
			if !strings.HasSuffix(unit, ".service") || strings.HasPrefix(unit, "user@") {
				continue
			}
			scope := "system"
			if user {
				scope = "user"
			}
			return Supervisor{Kind: Systemd, Name: unit, Scope: scope}
		}
	}
	return Supervisor{}
}

// The runit service that runs this process, as termux-services runs services on Termux: runsv is its parent, or the parent of the shell
// of the service's run script that did not hand itself over, and works in the folder of the service, which is named for it and sits in the
// folder of every service
func runsv() Supervisor {
	pid := os.Getppid()
	for range 2 {
		comm, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/comm")
		if err != nil {
			return Supervisor{}
		}
		if strings.TrimSpace(string(comm)) == "runsv" {
			dir, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/cwd")
			if err != nil || !filepath.IsAbs(dir) {
				return Supervisor{Kind: Runit}
			}
			return Supervisor{Kind: Runit, Name: filepath.Base(dir), Scope: filepath.Dir(dir)}
		}
		if pid = parentOf(pid); pid <= 1 {
			return Supervisor{}
		}
	}
	return Supervisor{}
}

// Parent of the process, as its stat file in /proc says; 0 when it can't be read
func parentOf(pid int) int {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0
	}
	// The name in parentheses may hold spaces and parentheses, so the fields are counted after the last closing one: state, then the parent
	end := strings.LastIndexByte(string(data), ')')
	if end < 0 {
		return 0
	}
	fields := strings.Fields(string(data)[end+1:])
	if len(fields) < 2 {
		return 0
	}
	parent, _ := strconv.Atoi(fields[1])
	return parent
}
