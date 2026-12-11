//go:build windows

package client

import (
	"fmt"
	"os/exec"
	"strconv"
	"syscall"

	"golang.org/x/sys/windows"

	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// group starts cmd in a process group of its own, so a cancel or timeout reaches everything the command started.
func group(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}

// killGroup kills cmd and its whole process tree with the system's taskkill.
func killGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	kill := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid))
	proc.HideWindow(kill)
	if kill.Run() != nil {
		cmd.Process.Kill()
	}
}

// osVersion names this computer's Windows release and its build, such as Windows 11 (build 10.0.22631).
func osVersion() string {
	v := windows.RtlGetVersion()
	return fmt.Sprintf("Windows %s (build %d.%d.%d)", proc.OSRelease(), v.MajorVersion, v.MinorVersion, v.BuildNumber)
}
