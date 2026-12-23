//go:build windows

package client

import (
	"fmt"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// deviceGroup starts cmd in a process group of its own, so a cancel or timeout reaches everything the command started.
func deviceGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NEW_PROCESS_GROUP
}

// deviceKill kills cmd and its whole process tree.
func deviceKill(cmd *exec.Cmd) {
	_ = proc.KillTree(cmd)
}

// deviceOSVersion returns this computer's Windows release and its build, such as Windows 11 (build 10.0.22631).
func deviceOSVersion() string {
	v := windows.RtlGetVersion()
	return fmt.Sprintf("Windows %s (build %d.%d.%d)", proc.OSRelease(), v.MajorVersion, v.MinorVersion, v.BuildNumber)
}
