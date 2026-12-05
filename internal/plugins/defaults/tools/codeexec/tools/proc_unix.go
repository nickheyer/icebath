//go:build !windows

package tools

import "os/exec"

// parentHandle does nothing on Unix: a local kernel dies with icebath through its process group, so it does not inherit any icebath handle.
func parentHandle(map[string]string, *exec.Cmd) func() { return func() {} }
