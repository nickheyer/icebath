package proc

import (
	"bufio"
	"bytes"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
)

// Installer pairs a system package manager with its package name.
type Installer struct {
	Manager, Package string
}

// Non-interactive install command prefixes for each package manager.
var installWords = map[string][]string{
	"apt-get": {"apt-get", "install", "-y"},
	"dnf":     {"dnf", "install", "-y"},
	"yum":     {"yum", "install", "-y"},
	"zypper":  {"zypper", "--non-interactive", "install"},
	"pacman":  {"pacman", "-S", "--needed", "--noconfirm"},
	"apk":     {"apk", "add"},
	"brew":    {"brew", "install"},
	"port":    {"port", "-N", "install"},
	"pkg":     {"pkg", "install", "-y"},
	"winget":  {"winget", "install", "--exact", "--silent", "--accept-package-agreements", "--accept-source-agreements", "--id"},
	"scoop":   {"scoop", "install"},
	"choco":   {"choco", "install", "-y"},
}

// System-wide package managers that require root privileges.
var rootManagers = []string{"apt-get", "dnf", "yum", "zypper", "pacman", "apk", "port"}

// Managers returns available package managers on PATH in platform preference order.
func Managers() []string {
	var candidates []string
	switch {
	case Termux():
		candidates = []string{"pkg"}
	case runtime.GOOS == "darwin":
		candidates = []string{"brew", "port"}
	case runtime.GOOS == "windows":
		candidates = []string{"winget", "scoop", "choco"}
	default:
		candidates = distributionManagers()
	}
	var found []string
	for _, name := range candidates {
		if _, err := exec.LookPath(name); err == nil {
			found = append(found, name)
		}
	}
	return found
}

// distributionManagers returns candidate package managers based on /etc/os-release ID and ID_LIKE.
func distributionManagers() []string {
	names := map[string]bool{}
	for _, path := range []string{"/etc/os-release", "/usr/lib/os-release"} {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		scanner := bufio.NewScanner(bytes.NewReader(data))
		for scanner.Scan() {
			key, value, ok := strings.Cut(scanner.Text(), "=")
			if ok && (key == "ID" || key == "ID_LIKE") {
				for _, name := range strings.Fields(strings.ReplaceAll(strings.ToLower(strings.Trim(value, `"'`)), ",", " ")) {
					names[name] = true
				}
			}
		}
		break
	}
	is := func(ids ...string) bool { return slices.ContainsFunc(ids, func(id string) bool { return names[id] }) }
	switch {
	case is("debian", "ubuntu", "linuxmint", "pop", "raspbian", "kali", "elementary"):
		return []string{"apt-get"}
	case is("rhel", "fedora", "centos", "rocky", "almalinux", "ol", "oracle", "amzn"):
		return []string{"dnf", "yum"}
	case is("arch", "manjaro", "endeavouros", "garuda", "artix"):
		return []string{"pacman"}
	case is("alpine"):
		return []string{"apk"}
	}
	for name := range names {
		if strings.Contains(name, "suse") || strings.HasPrefix(name, "sles") {
			return []string{"zypper"}
		}
	}
	return []string{"apt-get", "dnf", "yum", "zypper", "pacman", "apk"}
}

// Installs selects the first available package manager present in names.
func Installs(names map[string]string) (Installer, bool) {
	for _, manager := range Managers() {
		if name := names[manager]; name != "" {
			return Installer{Manager: manager, Package: name}, true
		}
	}
	return Installer{}, false
}

// Args returns the non-interactive install command arguments without sudo.
func (i Installer) Args() []string {
	return append(slices.Clone(installWords[i.Manager]), i.Package)
}

// Root reports whether running this installer requires sudo.
func (i Installer) Root() bool {
	return slices.Contains(rootManagers, i.Manager) && os.Geteuid() != 0
}

// Command returns the full install command string, prefixed with sudo when needed.
func (i Installer) Command() string {
	words := i.Args()
	if i.Root() {
		words = append([]string{"sudo"}, words...)
	}
	return strings.Join(words, " ")
}
