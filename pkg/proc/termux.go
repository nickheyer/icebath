package proc

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Folder of Termux's programs, libraries and settings as the app installs it, which PREFIX names in its shells
const termuxPrefix = "/data/data/com.termux/files/usr"

// Whether this process runs in Termux, the Linux userland of Android: Termux names its version in TERMUX_VERSION and its folder in PREFIX
func Termux() bool {
	return os.Getenv("TERMUX_VERSION") != "" || strings.Contains(os.Getenv("PREFIX"), "com.termux/files/usr")
}

// Whether this process runs on Android, a build for it or a shell of Termux
func Android() bool {
	return runtime.GOOS == "android" || Termux()
}

// Folder of Termux's programs, libraries and settings, PREFIX in its shells. Empty outside Termux
func TermuxPrefix() string {
	if !Termux() {
		return ""
	}
	if prefix := os.Getenv("PREFIX"); filepath.IsAbs(prefix) {
		return filepath.Clean(prefix)
	}
	return termuxPrefix
}

// The plain shell of the system that runs a command line: Termux's on Termux and Android's elsewhere on Android, which keeps no /bin,
// otherwise /bin/sh. A program of Go starts others by the system call, never through the libc Termux preloads to send /bin/sh to its own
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

// Whether the file is there and may be run
func executable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Mode()&0o111 != 0
}
