//go:build !windows

package tools

import "os/exec"

// parentHandle is a no-op on Unix because the kernel process group exits with icebath.
func parentHandle(map[string]string, *exec.Cmd) func() { return func() {} }
