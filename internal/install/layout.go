package install

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Folder the install script makes for the program and its stamp: the user's data folder's icebath on Linux and macOS
// (${XDG_DATA_HOME:-~/.local/share}/icebath) and Programs\icebath of the user's local application data on Windows, or /usr/local/lib/icebath
// for an install for everyone of the computer, as the script makes when it runs as root; empty when the system names no home
func Tree(system bool) string {
	if runtime.GOOS == "windows" {
		local := strings.TrimSpace(os.Getenv("LOCALAPPDATA"))
		if !filepath.IsAbs(local) {
			dir, err := os.UserCacheDir()
			if err != nil {
				return ""
			}
			local = dir
		}
		return filepath.Join(local, "Programs", "icebath")
	}
	if system {
		return filepath.Join("/usr", "local", "lib", "icebath")
	}
	if data := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); filepath.IsAbs(data) {
		return filepath.Join(data, "icebath")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "share", "icebath")
}

// Folder of the commands icebath puts on the person's PATH, the icebath command and the shell commands of profiles: ~/.local/bin, or
// /usr/local/bin for an install for everyone of the computer, or in Termux its own bin folder, the person's and on the PATH of every
// shell there; empty when the system names no home
func Bin(system bool) string {
	if prefix := proc.TermuxPrefix(); prefix != "" {
		return filepath.Join(prefix, "bin")
	}
	if system && runtime.GOOS != "windows" {
		return filepath.Join("/usr", "local", "bin")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "bin")
}

// Startup script the install script makes for an install for everyone of a computer whose PATH lacks /usr/local/bin, holding the marked
// line that puts it there
const ProfileScript = "/etc/profile.d/icebath.sh"

// Whether the install is one for everyone of the computer, as the script makes it when it runs as root
func (i Install) System() bool {
	return runtime.GOOS != "windows" && i.Tree != "" && filepath.Clean(i.Tree) == Tree(true)
}
