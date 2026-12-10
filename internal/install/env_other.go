//go:build !windows

package install

import (
	"os"
	"path/filepath"
	"syscall"
)

// Windows registry user PATH and environment variable stubs on non-Windows platforms.
func UserPath() []string { return nil }

func RemoveUserPath([]string) ([]string, error) { return nil, nil }

func AddUserPath(string) (bool, error) { return false, nil }

func UserVar(string) (string, bool) { return "", false }

func RemoveUserVar(string) (bool, error) { return false, nil }

// Windows Apps and Features registry stubs on non-Windows platforms.
func Apps(string) bool { return false }

func RemoveApps(string) (bool, error) { return false, nil }

// keepOwner restores the original file ownership when possible (such as under sudo).
func keepOwner(path string, info os.FileInfo) {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && (int(stat.Uid) != os.Getuid() || int(stat.Gid) != os.Getgid()) {
		os.Chown(path, int(stat.Uid), int(stat.Gid))
	}
}

// documentsFolder returns the user's Documents directory.
func documentsFolder(home string) string {
	return filepath.Join(home, "Documents")
}
