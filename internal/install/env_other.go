//go:build !windows

package install

import (
	"os"
	"path/filepath"
	"syscall"
)

// The user PATH and variables of the Windows registry, which no other system has
func UserPath() []string { return nil }

func RemoveUserPath([]string) ([]string, error) { return nil, nil }

func AddUserPath(string) (bool, error) { return false, nil }

func UserVar(string) (string, bool) { return "", false }

func RemoveUserVar(string) (bool, error) { return false, nil }

// The Apps and Features entries of Windows, which no other system has
func Apps(string) bool { return false }

func RemoveApps(string) (bool, error) { return false, nil }

// Gives a file written again the owner it had, where this process may, such as one an uninstall run with sudo changes in a user's home
func keepOwner(path string, info os.FileInfo) {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && (int(stat.Uid) != os.Getuid() || int(stat.Gid) != os.Getgid()) {
		os.Chown(path, int(stat.Uid), int(stat.Gid))
	}
}

// Documents folder of the user, which only the profiles of PowerShell on Windows are kept in
func documentsFolder(home string) string {
	return filepath.Join(home, "Documents")
}
