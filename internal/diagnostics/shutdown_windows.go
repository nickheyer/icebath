//go:build windows

package diagnostics

import (
	"context"
	"os"
	"os/exec"
	"syscall"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// stopSignals lists the signals a stop context can carry.
var stopSignals = []os.Signal{syscall.SIGTERM, os.Interrupt, syscall.SIGHUP}

// knownSignal returns the conventional name of the stop signal sig and reports whether sig is one.
func knownSignal(sig os.Signal) (string, bool) {
	switch sig {
	case syscall.SIGTERM:
		return "SIGTERM", true
	case os.Interrupt:
		return "SIGINT", true
	case syscall.SIGHUP:
		return "SIGHUP", true
	}
	return "", false
}

// listCommand returns a listing of running processes from tasklist, with no console window.
func listCommand(ctx context.Context, _ string, _ int) *exec.Cmd {
	return proc.Helper(ctx, nil, "tasklist", "/FO", "TABLE")
}

// detach starts cmd in its own process group, keeping the hidden console window proc.Helper set.
func detach(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= syscall.CREATE_NEW_PROCESS_GROUP
}
