//go:build windows

package speech

import "syscall"

// commandLine passes a raw command line string for cmd.exe parsing.
func commandLine(line string) *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CmdLine: line}
}
