//go:build !windows

package security

import "os"

// superuser reports whether the process is running with effective UID 0.
func superuser() (string, bool) {
	return "root", os.Geteuid() == 0
}

// sshdConfig returns the standard Unix sshd configuration path.
func sshdConfig() string {
	return "/etc/ssh/sshd_config"
}
