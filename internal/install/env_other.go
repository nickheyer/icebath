//go:build !windows

package install

import (
	"os"
	"path/filepath"
	"syscall"
)

// The user PATH and the user environment variables live in the Windows registry, which other systems do not have: they read as empty
// and changing them changes nothing.
func UserPath() []string { return nil }

func RemoveUserPath([]string) ([]string, error) { return nil, nil }

func AddUserPath(string) (bool, error) { return false, nil }

func UserVar(string) (string, bool) { return "", false }

func RemoveUserVar(string) (bool, error) { return false, nil }

// Apps and Features entries live in the Windows registry as well, so no such entry exists on other systems.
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
