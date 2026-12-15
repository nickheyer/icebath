package server

import (
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// startupFiles lists shell startup files in a home directory that execute on login.
var startupFiles = []string{".bashrc", ".bash_profile", ".bash_login", ".profile", ".zshrc", ".zprofile", ".zlogin", ".zshenv"}

// systemFiles and systemFolders list POSIX account and privilege files that workspace APIs must never modify.
var (
	systemFiles   = []string{"/etc/sudoers", "/etc/passwd", "/etc/shadow"}
	systemFolders = []string{"/etc/sudoers.d", "/etc/systemd"}
)

// under reports whether p is base or lies beneath it, both slash-separated and clean.
func under(p, base string) bool {
	base = strings.TrimSuffix(base, "/")
	return base != "" && (p == base || strings.HasPrefix(p, base+"/"))
}

// guarded reports whether remote path p is a home shell startup file or a system account/privilege file that non-local callers may not
// write or rename. Local host paths are checked by the tool write guards instead.
func guarded(p, home string) bool {
	// Clean both paths first so doubled or trailing separators cannot bypass matching.
	p = path.Clean(p)
	if home != "" {
		home = path.Clean(home)
	}
	if home != "" && home != "/" && path.Dir(p) == home && slices.Contains(startupFiles, path.Base(p)) {
		return true
	}
	return system(p)
}

// system reports whether remote path p is a system account or privilege file that workspace writes and renames must never modify.
func system(p string) bool {
	p = path.Clean(p)
	return slices.Contains(systemFiles, p) || slices.ContainsFunc(systemFolders, func(folder string) bool { return under(p, folder) })
}

// dataOff returns where icebath's data directory sits under remote home, preserving its relative path under hostHome when
// located there or falling back to its basename directly under home.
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
