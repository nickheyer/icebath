//go:build !linux && !darwin && !windows && !freebsd && !netbsd && !openbsd && !dragonfly

package fence

import "os/exec"

// apply is a no-op on platforms without an OS-level protection mechanism.
func apply([]string) bool { return true }

func start(cmd *exec.Cmd, _ []string) error { return cmd.Start() }

func lift(_, _ []string) func() { return func() {} }

func renew([]string) {}

func state() State {
	return State{Why: "This operating system does not provide a mechanism to protect files from child commands."}
}

func elevates() bool { return true }
