//go:build !linux

package git

import "os/exec"

// owned is a no-op on non-Linux platforms.
func owned(*exec.Cmd) {}
