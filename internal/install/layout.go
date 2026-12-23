package install

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Tree returns the installer target directory for the binary and stamp file (system-wide if system is true on Unix).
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

// Bin returns the directory where icebath installs PATH launcher commands.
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

// ProfileScript is the system-wide profile script created when /usr/local/bin is not on the default PATH.
const ProfileScript = "/etc/profile.d/icebath.sh"

// System reports whether this installation is a system-wide root install.
func (i Install) System() bool {
	return runtime.GOOS != "windows" && i.Tree != "" && filepath.Clean(i.Tree) == Tree(true)
}
