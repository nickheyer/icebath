//go:build !windows

package speech

import "syscall"

// commandLine returns nil on non-Windows platforms.
func commandLine(string) *syscall.SysProcAttr { return nil }
