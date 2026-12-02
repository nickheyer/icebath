//go:build !windows

package security

import "os"

// Whether icebath runs as root, the user named so
func superuser() (string, bool) {
	return "root", os.Geteuid() == 0
}

// Settings file of the SSH server of this computer
func sshdConfig() string {
	return "/etc/ssh/sshd_config"
}
