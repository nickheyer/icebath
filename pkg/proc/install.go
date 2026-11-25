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

// How a program of the system's own packages is installed on this computer: the package manager that installs it and the name of the
// package there
type Installer struct {
	Manager, Package string
}

// Words each package manager installs a package with, asking nothing, the package last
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

// Package managers that install for the whole computer, so a user who is not root runs them through sudo
var rootManagers = []string{"apt-get", "dnf", "yum", "zypper", "pacman", "apk", "port"}

// Package managers of this system whose program is on the search path, the one that installs its programs first: pkg in Termux,
// Homebrew then MacPorts on macOS, winget, Scoop then Chocolatey on Windows, the distribution's own on Linux by what os-release says of it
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

// Package managers to look for on this Linux, by the distribution and the ones it is like that os-release names; every one in turn when it
// names none known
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

// The first package manager of this system that has the package, under the name each manager gives it; false when none of them does
func Installs(names map[string]string) (Installer, bool) {
	for _, manager := range Managers() {
		if name := names[manager]; name != "" {
			return Installer{Manager: manager, Package: name}, true
		}
	}
	return Installer{}, false
}

// Words of the install, asking nothing, without sudo
func (i Installer) Args() []string {
	return append(slices.Clone(installWords[i.Manager]), i.Package)
}

// Whether the manager installs for the whole computer and the user is not root, so it runs through sudo
func (i Installer) Root() bool {
	return slices.Contains(rootManagers, i.Manager) && os.Geteuid() != 0
}

// The command a person types to install the package, sudo before it where they need it
func (i Installer) Command() string {
	words := i.Args()
	if i.Root() {
		words = append([]string{"sudo"}, words...)
	}
	return strings.Join(words, " ")
}
