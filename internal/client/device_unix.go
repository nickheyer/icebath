//go:build !windows

package client

import (
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// deviceGroup starts cmd in a process group of its own, so a cancel or timeout reaches everything the command started.
func deviceGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// deviceKill kills cmd's process group.
func deviceKill(cmd *exec.Cmd) {
	_ = proc.KillTree(cmd)
}

// deviceOSVersion returns this computer's system the way people say it: the macOS version, the Linux distribution, or the system and
// its release.
func deviceOSVersion() string {
	release := proc.OSRelease()
	switch runtime.GOOS {
	case "darwin":
		return strings.TrimSpace("macOS " + release)
	case "linux":
		if pretty := linuxDistribution(); pretty != "" {
			return pretty
		}
		return strings.TrimSpace("Linux " + release)
	}
	return strings.TrimSpace(runtime.GOOS + " " + release)
}

// linuxDistribution returns the PRETTY_NAME of the Linux distribution from os-release, or "".
func linuxDistribution() string {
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
