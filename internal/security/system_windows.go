//go:build windows

package security

import (
	"cmp"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// Whether icebath runs as an administrator whose rights Windows raised, named so
func superuser() (string, bool) {
	return "an administrator with raised rights", windows.GetCurrentProcessToken().IsElevated()
}

// Settings file of the OpenSSH server of Windows
func sshdConfig() string {
	return filepath.Join(cmp.Or(os.Getenv("ProgramData"), `C:\ProgramData`), "ssh", "sshd_config")
}
