//go:build !windows

package tools

import "os/exec"

// A kernel of this machine dies with icebath through its owned group, so it inherits no handle of icebath's
func parentHandle(map[string]string, *exec.Cmd) func() { return func() {} }
