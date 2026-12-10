//go:build windows

package security

import (
	"cmp"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// superuser reports whether the process token is elevated on Windows.
func superuser() (string, bool) {
	return "an elevated administrator", windows.GetCurrentProcessToken().IsElevated()
}

// sshdConfig returns the Windows OpenSSH server configuration path.
func sshdConfig() string {
	return filepath.Join(cmp.Or(os.Getenv("ProgramData"), `C:\ProgramData`), "ssh", "sshd_config")
}
