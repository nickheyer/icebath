//go:build !windows

package client

import (
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// group starts cmd in a process group of its own, so a cancel or timeout reaches everything the command started.
func group(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killGroup kills cmd's process group.
func killGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	if syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) != nil {
		cmd.Process.Kill()
	}
}

// osVersion names this computer's system as a person does: the macOS version, the Linux distribution, or the system and its release.
func osVersion() string {
	release := proc.OSRelease()
	switch runtime.GOOS {
	case "darwin":
		return strings.TrimSpace("macOS " + release)
	case "linux":
		if pretty := distribution(); pretty != "" {
			return pretty
		}
		return strings.TrimSpace("Linux " + release)
	}
	return strings.TrimSpace(runtime.GOOS + " " + release)
}

// distribution returns the PRETTY_NAME of the Linux distribution from os-release, or "".
func distribution() string {
	for _, path := range []string{"/etc/os-release", "/usr/lib/os-release"} {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		for line := range strings.Lines(string(data)) {
			value, ok := strings.CutPrefix(strings.TrimSpace(line), "PRETTY_NAME=")
			if !ok {
				continue
			}
			if unquoted, err := strconv.Unquote(value); err == nil {
				value = unquoted
			}
			return strings.TrimSpace(strings.Trim(value, `"'`))
		}
		return ""
	}
	return ""
}
