package server

import (
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// startupFiles are the shell startup files of a home, which run code at every login.
var startupFiles = []string{".bashrc", ".bash_profile", ".bash_login", ".profile", ".zshrc", ".zprofile", ".zlogin", ".zshenv"}

// systemFiles and systemFolders are account and privilege files of a POSIX system that workspace files never change.
var (
	systemFiles   = []string{"/etc/sudoers", "/etc/passwd", "/etc/shadow"}
	systemFolders = []string{"/etc/sudoers.d", "/etc/systemd"}
)

// under reports whether p is base or lies beneath it, both slash-separated and clean.
func under(p, base string) bool {
	base = strings.TrimSuffix(base, "/")
	return base != "" && (p == base || strings.HasPrefix(p, base+"/"))
}

// guarded reports whether p, a path off this computer, is one a write or rename never touches there: a shell startup file of the
// workspace user's home, or an account or privilege file of the system. On this computer the tool write guards judge these.
func guarded(p, home string) bool {
	// Both are cleaned first, so a doubled or trailing separator never hides a guarded file.
	p = path.Clean(p)
	if home != "" {
		home = path.Clean(home)
	}
	if home != "" && home != "/" && path.Dir(p) == home && slices.Contains(startupFiles, path.Base(p)) {
		return true
	}
	if slices.Contains(systemFiles, p) {
		return true
	}
	return slices.ContainsFunc(systemFolders, func(folder string) bool { return under(p, folder) })
}

// dataOff returns where icebath's data folder sits under home on the workspace machine: at the place it has under this computer's
// home, or named as on this computer directly under home when it lives elsewhere here.
func dataOff(dir, hostHome, home string) string {
	if home == "" || home == "/" {
		return ""
	}
	if hostHome != "" {
		if rel, err := filepath.Rel(hostHome, dir); err == nil && filepath.IsLocal(rel) && rel != "." {
			return path.Join(home, filepath.ToSlash(rel))
		}
	}
	return path.Join(home, filepath.Base(dir))
}
