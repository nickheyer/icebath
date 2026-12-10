package proc

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Default Termux usr prefix path.
const termuxPrefix = "/data/data/com.termux/files/usr"

// Termux reports whether the process is running inside a Termux environment.
func Termux() bool {
	return os.Getenv("TERMUX_VERSION") != "" || strings.Contains(os.Getenv("PREFIX"), "com.termux/files/usr")
}

// Android reports whether the host is Android or Termux.
func Android() bool {
	return runtime.GOOS == "android" || Termux()
}

// TermuxPrefix returns the cleaned Termux PREFIX path, or "" outside Termux.
func TermuxPrefix() string {
	if !Termux() {
		return ""
	}
	if prefix := os.Getenv("PREFIX"); filepath.IsAbs(prefix) {
		return filepath.Clean(prefix)
	}
	return termuxPrefix
}

// Shell returns the system POSIX shell path for Termux, Android, or standard Unix.
func Shell() string {
	if prefix := TermuxPrefix(); prefix != "" {
		if sh := filepath.Join(prefix, "bin", "sh"); executable(sh) {
			return sh
		}
	}
	if Android() {
		return "/system/bin/sh"
	}
	return "/bin/sh"
}

// executable reports whether path is an executable non-directory file.
func executable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Mode()&0o111 != 0
}
