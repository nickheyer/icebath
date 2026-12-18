package install

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Timeout for querying system package databases.
const ownerWait = 5 * time.Second

// Path substrings identifying external package managers.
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

// Pattern stripping version and release suffixes from Alpine package names.
var apkVersion = lazyRegexp(`^(.+)-[0-9][^-]*-r[0-9]+$`)

// Owner detects any external package manager or container image owning exe, ignoring local stamp files.
func Owner(exe string) (Method, string) {
	return owner(context.Background(), exe)
}

// owner inspects image provenance, package layouts, and OS package databases to determine ownership of exe. A canceled ctx ends the
// package database queries.
func owner(ctx context.Context, exe string) (Method, string) {
	if marker, there, _ := Marker(); there && marker.Describes(exe) {
		return Image, marker.Image
	}
	if runtime.GOOS == "windows" && wingetPackage(exe) != "" {
		return WinGet, WinGetID
	}
	if runtime.GOOS == "windows" && chocolateyPackage(exe) != "" {
		return Chocolatey, ""
	}
	// Check Python wheel metadata before path prefixes so pip installs inside Homebrew Python are detected as Pip.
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
	if method, pkg := packaged(ctx, exe); method != Loose {
		return method, pkg
	}
	if Contained() {
		return Image, ""
	}
	return Loose, ""
}

// packaged queries dpkg, rpm, pacman, and apk to see if an OS package owns exe. A query that ctx ends counts as no answer, and no query
// starts once ctx has ended.
func packaged(ctx context.Context, exe string) (Method, string) {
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
			if m := apkVersion().FindStringSubmatch(strings.TrimSpace(name)); m != nil {
				return m[1]
			}
			return strings.TrimSpace(name)
		}},
	} {
		if ctx.Err() != nil {
			return Loose, ""
		}
		if _, err := exec.LookPath(query.argv[0]); err != nil {
			continue
		}
		asked, cancel := context.WithTimeout(ctx, ownerWait)
		out, err := proc.Helper(asked, nil, query.argv...).Output()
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

// stewardOf returns the human-readable manager name for method, or empty if self-managed.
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

// Said returns a display label describing how icebath was installed.
func (i Install) Said() string {
	switch i.Method {
	case Script:
		return "Install script"
	case Checkout:
		return "Source checkout"
	case Pinned:
		return "Pinned developer build"
	case Loose:
		return "Manual install or go install"
	case Deb:
		return "Debian package"
	case RPM:
		return "RPM package"
	case Pacman:
		return "Arch package"
	case APK:
		return "Alpine package"
	case Image:
		return "Container image"
	case Pip:
		if p, ok := pythonOf(i.Program); ok {
			return p.tool
		}
	}
	return stewardOf(i.Method)
}

// Suffix for Windows package manager instructions since Windows locks running executables.
const closed = "after closing all icebath terminals and servers."

// elevated returns an administrator prompt suffix for machine-wide installs.
func (i Install) elevated() string {
	if held, ok := i.Held(); ok && held.Machine {
		return " from an administrator terminal"
	}
	return ""
}

// named returns the detected package name or fallback.
func (i Install) named(fallback string) string {
	if i.Package != "" {
		return i.Package
	}
	return fallback
}

// image returns the container image reference from provenance or the default published image.
func (i Install) image() string {
	if i.Method == Image && i.Package != "" {
		return i.Package
	}
	return publishedImage
}

// removedBy formats a short message explaining which external tool removes the binary.
func removedBy(tool, command string, administrator bool) string {
	if administrator {
		return "Administrators remove it with " + command + "."
	}
	return tool + " removes it with " + command + "."
}

// Removal returns a brief explanation and command when an external tool manages binary removal, or empty if self-managed.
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

// Updating returns update instructions for externally managed or pinned installs, or empty if icebath self-updates.
func (i Install) Updating() string {
	switch i.Method {
	case Pinned:
		return "This pinned build does not auto-update. Request a newer build from the developer."
	case WinGet:
		return "WinGet installed icebath; update it with winget upgrade --id " + WinGetID + " --exact" + i.elevated() + ", " + closed
	case Scoop:
		return "Scoop installed icebath; update it with scoop update icebath, " + closed
	case Homebrew:
		return "Homebrew installed icebath; update it with brew upgrade --cask icebath."
	case Chocolatey:
		return "Chocolatey installed icebath; update it with choco upgrade icebath" + i.elevated() + ", " + closed
	case Nix:
		return nixUpdating()
	case Deb:
		if proc.Termux() {
			return "icebath is managed by Termux; update it with pkg upgrade " + i.named("icebath") + "."
		}
		return "icebath is managed by apt; update it with sudo apt update && sudo apt install --only-upgrade " + i.named("icebath") + "."
	case RPM:
		return "icebath is managed by dnf; update it with sudo dnf upgrade " + i.named("icebath") + "."
	case Pacman:
		if proc.Termux() {
			return "icebath is managed by Termux; update it with pkg upgrade " + i.named("icebath") + "."
		}
		return "icebath is managed by an Arch package; update it with paru -Syu " + i.named("icebath-bin") + "."
	case APK:
		return "icebath is managed by apk; update it with apk upgrade " + i.named("icebath") + "."
	case Pip:
		if p, ok := pythonOf(i.Program); ok {
			return p.updating()
		}
		return "icebath was installed with Python packaging; update it using the tool that installed it (for example pipx upgrade " + PyPIName + ")."
	case Image:
		engine := imageEngine()
		marker, _, _ := Marker()
		return "icebath is running from container image " + i.image() + "; pull the new image with " + engine + " pull " + i.image() +
			":" + marker.Tag() + " and recreate the container (for example " + engine + " compose up -d --force-recreate)."
	}
	return ""
}
