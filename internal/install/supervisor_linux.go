package install

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// supervisor detects a supervising systemd unit from INVOCATION_ID and /proc/self/cgroup, falling back to runit and s6. Every process
// below a systemd service inherits INVOCATION_ID, such as a shell in a terminal app that runs as a service, so the unit counts only when
// this process is its main process: the one systemd started, which SYSTEMD_EXEC_PID names, or on a systemd too old to set it, a child
// of systemd itself.
func supervisor() Supervisor {
	if os.Getenv("INVOCATION_ID") == "" {
		return runsv()
	}
	if started := os.Getenv("SYSTEMD_EXEC_PID"); started != "" {
		if started != strconv.Itoa(os.Getpid()) {
			return Supervisor{}
		}
	} else if comm(os.Getppid()) != "systemd" {
		return Supervisor{}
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

// runsv inspects parent processes up to depth 2 to detect a supervising runsv or s6-supervise process and its service directory.
func runsv() Supervisor {
	pid := os.Getppid()
	for range 2 {
		kind := ""
		switch comm(pid) {
		case "":
			return Supervisor{}
		case "runsv":
			kind = Runit
		case "s6-supervise":
			kind = S6
		}
		if kind != "" {
			dir, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/cwd")
			if err != nil || !filepath.IsAbs(dir) {
				return Supervisor{Kind: kind}
			}
			return Supervisor{Kind: kind, Name: filepath.Base(dir), Scope: filepath.Dir(dir)}
		}
		if pid = parentOf(pid); pid <= 1 {
			return Supervisor{}
		}
	}
	return Supervisor{}
}

// comm returns the program name of the process pid, or empty when it cannot be read.
func comm(pid int) string {
	name, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/comm")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(name))
}

// parentOf returns the parent PID for pid from /proc/<pid>/stat, or 0 on error.
func parentOf(pid int) int {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0
	}
	// Process names in /proc/<pid>/stat may contain spaces or parentheses, so parse fields after the last ')'.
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
