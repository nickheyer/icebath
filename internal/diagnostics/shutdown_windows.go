//go:build windows

package diagnostics

import (
	"context"
	"os"
	"os/exec"
	"syscall"

	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// stopSignals lists the signals a stop context can carry.
var stopSignals = []os.Signal{syscall.SIGTERM, os.Interrupt, syscall.SIGHUP}

// signalNames maps stop signals to their conventional names.
var signalNames = map[os.Signal]string{syscall.SIGTERM: "SIGTERM", os.Interrupt: "SIGINT", syscall.SIGHUP: "SIGHUP"}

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
