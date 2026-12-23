//go:build !windows

package diagnostics

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"syscall"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// stopSignals lists the signals a stop context can carry.
var stopSignals = []os.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGUSR1, syscall.SIGUSR2}

// knownSignal returns the conventional name of the stop signal sig and reports whether sig is one.
func knownSignal(sig os.Signal) (string, bool) {
	switch sig {
	case syscall.SIGTERM:
		return "SIGTERM", true
	case syscall.SIGINT:
		return "SIGINT", true
	case syscall.SIGHUP:
		return "SIGHUP", true
	case syscall.SIGQUIT:
		return "SIGQUIT", true
	case syscall.SIGUSR1:
		return "SIGUSR1", true
	case syscall.SIGUSR2:
		return "SIGUSR2", true
	}
	return "", false
}

// listCommand returns a POSIX shell listing of processes (identity and resource columns, never command lines), this process's tree, the
// load average, and recent kernel kill messages. sort is used rather than GNU ps sorting so BSD ps produces a listing too.
func listCommand(ctx context.Context, signal string, self int) *exec.Cmd {
	script := "echo '=== shutdown diagnostic @ " + signal + " ==='; " +
		"echo '--- date ---'; date -u +%Y-%m-%dT%H:%M:%SZ; " +
		"echo '--- ps (top 60 by cpu, comm only) ---'; " +
		"ps -eo pid,ppid,user,pcpu,pmem,stat,comm 2>/dev/null | { IFS= read -r h; echo \"$h\"; sort -nrk4; } | head -60; " +
		"echo '--- pstree of self ---'; pstree -pl " + strconv.Itoa(self) + " 2>/dev/null | head -40 || true; " +
		"echo '--- loadavg ---'; cat /proc/loadavg 2>/dev/null || sysctl -n vm.loadavg 2>/dev/null || true; " +
		"echo '--- recent dmesg (oom/killed) ---'; " +
		"dmesg -T 2>/dev/null | tail -20 || journalctl --user -n 20 --no-pager 2>/dev/null | tail -20 || true; " +
		"echo '=== end ==='"
	return proc.Helper(ctx, []string{"XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS"}, bounded("/bin/sh", "-c", script)...)
}

// detach starts cmd in its own session.
func detach(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setsid = true
}
