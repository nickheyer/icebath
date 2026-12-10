package install

import (
	"context"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Longest a question to the system's package database may take
const ownerWait = 5 * time.Second

// Where package managers keep the programs they install, by a part of the path
var layouts = []struct {
	part   string
	method Method
}{
	{"/nix/store/", Nix},
	{"/Cellar/", Homebrew},
	{"/Caskroom/", Homebrew},
	{"/opt/homebrew/", Homebrew},
	{"/home/linuxbrew/.linuxbrew/", Homebrew},
	{`\scoop\apps\`, Scoop},
	{`\scoop\shims\`, Scoop},
	{`\WinGet\Packages\`, WinGet},
	{`\WinGet\Links\`, WinGet},
	{`\chocolatey\lib\`, Chocolatey},
	{`\chocolatey\bin\`, Chocolatey},
	{"/pipx/venvs/", Pip},
	{`\pipx\venvs\`, Pip},
	{"/site-packages/", Pip},
	{`\site-packages\`, Pip},
}

// Version and release at the end of an Alpine package's name
var apkVersion = regexp.MustCompile(`^(.+)-[0-9][^-]*-r[0-9]+$`)

// What owns the program at the path when icebath does not, and the name it holds it under, from the image marker, the layouts of package
// managers and the system's package database alone, whatever a stamp beside it says. Loose for none
func Owner(exe string) (Method, string) {
	return owner(exe)
}

// What owns the program at the path when icebath does not, and the name it holds it under: its image when the image's marker describes it,
// a package manager by the place it keeps programs in, or the system's package database. Loose for none
func owner(exe string) (Method, string) {
	if marker, there, _ := Marker(); there && marker.Describes(exe) {
		return Image, marker.Image
	}
	if runtime.GOOS == "windows" && wingetPackage(exe) != "" {
		return WinGet, WinGetID
	}
	if runtime.GOOS == "windows" && chocolateyPackage(exe) != "" {
		return Chocolatey, ""
	}
	// pip's record of the wheel is asked before the folders of package managers, such as a pip of Homebrew's Python under /opt/homebrew
	if _, ok := pythonOf(exe); ok {
		return Pip, PyPIName
	}
	match := exe
	if runtime.GOOS == "windows" {
		match = strings.ToLower(exe)
	}
	for _, layout := range layouts {
		part := layout.part
		if runtime.GOOS == "windows" {
			part = strings.ToLower(part)
		}
		if strings.Contains(match, part) {
			return layout.method, ""
		}
	}
	if home, err := os.UserHomeDir(); err == nil && fsx.Within(exe, home) {
		return Loose, ""
	}
	if method, pkg := packaged(exe); method != Loose {
		return method, pkg
	}
	if Contained() {
		return Image, ""
	}
	return Loose, ""
}

// Package of the system's package database that holds the program, asked of dpkg, rpm, pacman and apk where they are. Loose for none
func packaged(exe string) (Method, string) {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return Loose, ""
	}
	for _, query := range []struct {
		method Method
		argv   []string
		name   func(out string) string
	}{
		{Deb, []string{"dpkg-query", "-S", exe}, func(out string) string {
			name, _, _ := strings.Cut(out, ":")
			return name
		}},
		{RPM, []string{"rpm", "-qf", "--qf", "%{NAME}", exe}, func(out string) string { return out }},
		{Pacman, []string{"pacman", "-Qqo", exe}, func(out string) string { return out }},
		{APK, []string{"apk", "info", "--who-owns", exe}, func(out string) string {
			_, name, ok := strings.Cut(out, " is owned by ")
			if !ok {
				return ""
			}
			if m := apkVersion.FindStringSubmatch(strings.TrimSpace(name)); m != nil {
				return m[1]
			}
			return strings.TrimSpace(name)
		}},
	} {
		if _, err := exec.LookPath(query.argv[0]); err != nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), ownerWait)
		out, err := proc.Helper(ctx, nil, query.argv...).Output()
		cancel()
		if err != nil {
			continue
		}
		first, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
		if name := strings.TrimSpace(query.name(strings.TrimSpace(first))); name != "" {
			return query.method, name
		}
	}
	return Loose, ""
}

// Who owns a program of the method, as a user names them. Empty when icebath owns it or a checkout holds it
func stewardOf(method Method) string {
	switch method {
	case WinGet:
		return "WinGet"
	case Scoop:
		return "Scoop"
	case Homebrew:
		return "Homebrew"
	case Chocolatey:
		return "Chocolatey"
	case Nix:
		return "Nix"
	case Deb:
		return "a Debian package"
	case RPM:
		return "an RPM package"
	case Pacman:
		return "an Arch package"
	case APK:
		return "an Alpine package"
	case Pip:
		return pip
	case Image:
		return "the container image"
	}
	return ""
}

// How the program came onto this computer, as a user reads it at the start of a line
func (i Install) Said() string {
	switch i.Method {
	case Script:
		return "The install script"
	case Checkout:
		return "Built in a source checkout"
	case Pinned:
		return "A build of one commit a developer gave out"
	case Loose:
		return "Placed by hand or by go install"
	case Deb:
		return "A Debian package"
	case RPM:
		return "An RPM package"
	case Pacman:
		return "An Arch package"
	case APK:
		return "An Alpine package"
	case Image:
		return "The container image"
	case Pip:
		if p, ok := pythonOf(i.Program); ok {
			return p.tool
		}
	}
	return stewardOf(i.Method)
}

// What the command of a package manager of Windows waits for, as Windows keeps a running program from being replaced or removed
const closed = "once every icebath terminal and server is closed."

// Where the command of a package manager runs for a program it installed for every user of the computer: a terminal of an administrator;
// nothing for a program of the user alone
func (i Install) elevated() string {
	if held, ok := i.Held(); ok && held.Machine {
		return " in a terminal run as administrator"
	}
	return ""
}

// Name of the package holding the program, otherwise the name the method publishes icebath under
func (i Install) named(fallback string) string {
	if i.Package != "" {
		return i.Package
	}
	return fallback
}

// Image the program runs from, as its marker or the publisher names it
func (i Install) image() string {
	if i.Method == Image && i.Package != "" {
		return i.Package
	}
	return publishedImage
}

// removedBy returns why an uninstall keeps a program another tool removes, as one statement that ends with the command. A program
// installed for every user of a Windows computer needs an administrator terminal.
func removedBy(tool, command string, administrator bool) string {
	if administrator {
		return "Administrators remove it with " + command + "."
	}
	return tool + " removes it with " + command + "."
}

// Removal returns why an uninstall keeps the program, as one statement of 5 to 10 words that ends with the command that removes it. It is
// empty when icebath removes the program itself.
func (i Install) Removal() string {
	machine := false
	if held, ok := i.Held(); ok && held.Machine {
		machine = true
	}
	switch i.Method {
	case Checkout:
		return "It belongs to your source checkout at " + i.Checkout + "."
	case WinGet:
		return removedBy("WinGet", "winget uninstall --id "+WinGetID+" --exact", machine)
	case Scoop:
		return removedBy("Scoop", "scoop uninstall icebath", false)
	case Homebrew:
		return removedBy("Homebrew", "brew uninstall icebath", false)
	case Chocolatey:
		return removedBy("Chocolatey", "choco uninstall icebath", machine)
	case Nix:
		return nixRemoval()
	case Deb:
		if proc.Termux() {
			return removedBy("Termux", "pkg uninstall "+i.named("icebath"), false)
		}
		return removedBy("apt", "sudo apt remove "+i.named("icebath"), false)
	case RPM:
		return removedBy("dnf", "sudo dnf remove "+i.named("icebath"), false)
	case Pacman:
		if proc.Termux() {
			return removedBy("Termux", "pkg uninstall "+i.named("icebath"), false)
		}
		return removedBy("pacman", "sudo pacman -R "+i.named("icebath-bin"), false)
	case APK:
		return removedBy("apk", "sudo apk del "+i.named("icebath"), false)
	case Pip:
		if p, ok := pythonOf(i.Program); ok {
			return p.removal()
		}
		return removedBy("pipx", "pipx uninstall "+PyPIName, false)
	case Image:
		engine := imageEngine()
		title := engine
		if engine != "" {
			title = strings.ToUpper(engine[:1]) + engine[1:]
		}
		return removedBy(title, engine+" rmi -f "+i.image(), false)
	}
	return ""
}

// Words of what updates the program when icebath does not update it itself, whole sentences with the command. Empty when it does, as for
// an install of the script, a loose program and a checkout, which the update builds again
func (i Install) Updating() string {
	switch i.Method {
	case Pinned:
		return "This build doesn't get updates. Ask the developer who gave it to you for a new build."
	case WinGet:
		return "WinGet installed icebath, so update it with winget upgrade --id " + WinGetID + " --exact" + i.elevated() + ", " + closed
	case Scoop:
		return "Scoop installed icebath, so update it with scoop update icebath, " + closed
	case Homebrew:
		return "Homebrew installed icebath, so update it with brew upgrade --cask icebath."
	case Chocolatey:
		return "Chocolatey installed icebath, so update it with choco upgrade icebath" + i.elevated() + ", " + closed
	case Nix:
		return nixUpdating()
	case Deb:
		if proc.Termux() {
			return "A Termux package holds icebath, so update it with pkg upgrade " + i.named("icebath") + "."
		}
		return "A Debian package holds icebath, so update it with sudo apt update && sudo apt install --only-upgrade " + i.named("icebath") + "."
	case RPM:
		return "An RPM package holds icebath, so update it with sudo dnf upgrade " + i.named("icebath") + "."
	case Pacman:
		if proc.Termux() {
			return "A Termux package holds icebath, so update it with pkg upgrade " + i.named("icebath") + "."
		}
		return "An Arch package holds icebath, so update it with paru -Syu " + i.named("icebath-bin") + "."
	case APK:
		return "An Alpine package holds icebath, so update it with apk upgrade " + i.named("icebath") + "."
	case Pip:
		if p, ok := pythonOf(i.Program); ok {
			return p.updating()
		}
		return "pip installed icebath, so update it with the pip, pipx or uv that installed it: pipx upgrade " + PyPIName + "."
	case Image:
		engine := imageEngine()
		marker, _, _ := Marker()
		return "icebath runs from the container image " + i.image() + " here, so pull the new image with " + engine + " pull " + i.image() +
			":" + marker.Tag() + ", then make the container again, such as with " + engine + " compose up -d --force-recreate."
	}
	return ""
}
