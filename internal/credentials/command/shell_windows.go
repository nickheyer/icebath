//go:build windows

package command

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/windows"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// shell runs line via cmd.exe without AutoRun scripts or a visible console window.
func shell(ctx context.Context, line string) *exec.Cmd {
	program := interpreter()
	cmd := exec.CommandContext(ctx, program)
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `"` + program + `" /d /s /c "` + line + `"`}
	proc.HideWindow(cmd)
	return cmd
}

// interpreter returns the path to cmd.exe from ComSpec or the Windows system directory.
func interpreter() string {
	if program := os.Getenv("ComSpec"); program != "" {
		return program
	}
	if dir, err := windows.GetSystemDirectory(); err == nil {
		return filepath.Join(dir, "cmd.exe")
	}
	return "cmd.exe"
}
