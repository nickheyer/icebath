package install

import (
	"encoding/xml"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// WinGetID is the icebath package identifier in the WinGet repository.
const WinGetID = "lotekrelay.icebath"

// Held describes package-manager metadata for an externally managed icebath installation.
type Held struct {
	// Package manager name (matching Install.Steward).
	By string
	// Package installation directory.
	Folder string
	// Recorded package version, or empty if unavailable.
	Version string
	// True if installed system-wide for all users.
	Machine bool
	// Command path on PATH that resolves to this binary, if any.
	Command string
	// Path or registry key to the package manager's metadata record, if readable.
	Record string
	// True if the package manager's metadata record is missing, so updates will skip it.
	Lost bool
	// Complete instructions and command to reinstall or repair the package.
	Repair string
	// Reason the package manager cannot update or remove the binary (for example, a missing Python interpreter).
	Unusable string
}

// Held returns package-manager metadata for this installation, or false if unmanaged or unsupported.
func (i Install) Held() (Held, bool) {
	switch i.Method {
	case WinGet:
		return i.winget(), true
	case Chocolatey:
		return i.chocolatey(), true
	case Deb, RPM, Pacman, APK:
		return i.system(), true
	case Pip:
		return i.pythonHeld(), true
	}
	return Held{}, false
}

// chocolateyPackage locates the Chocolatey package directory containing exe, or returns empty.
func chocolateyPackage(exe string) string {
	for dir := filepath.Dir(exe); exe != ""; dir = filepath.Dir(dir) {
		parent := filepath.Dir(dir)
		if strings.EqualFold(filepath.Base(dir), "icebath") && strings.EqualFold(filepath.Base(parent), "lib") {
			root := filepath.Dir(parent)
			named := os.Getenv("ChocolateyInstall")
			if named != "" && folded(named) == folded(root) || fsx.IsFile(filepath.Join(root, "choco.exe")) {
				return dir
			}
		}
		if parent == dir {
			return ""
		}
	}
	return ""
}

// chocolatey inspects Chocolatey's package directory, nuspec record, and bin shim.
func (i Install) chocolatey() Held {
	h := Held{By: stewardOf(Chocolatey), Folder: chocolateyPackage(i.Program), Machine: true}
	if h.Folder != "" {
		root := filepath.Dir(filepath.Dir(h.Folder))
		if shim := filepath.Join(root, "bin", "icebath.exe"); fsx.IsFile(shim) {
			h.Command = shim
		}
		h.Record = filepath.Join(h.Folder, "icebath.nuspec")
		h.Version, h.Lost = nuspecVersion(h.Record)
		if home, err := os.UserHomeDir(); err == nil && fsx.Within(h.Folder, home) {
			h.Machine = false
		}
	}
	elevated := ""
	if h.Machine {
		elevated = " in a shell run as administrator"
	}
	h.Repair = "Reinstall with choco install icebath --force" + elevated + ", " + closed
	return h
}

// nuspecVersion reads the package version from a nuspec file, reporting whether it is missing or invalid.
func nuspecVersion(path string) (string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", true
	}
	var doc struct {
		Metadata struct {
			Version string `xml:"version"`
		} `xml:"metadata"`
	}
	if xml.Unmarshal(data, &doc) != nil || strings.TrimSpace(doc.Metadata.Version) == "" {
		return "", true
	}
	return strings.TrimSpace(doc.Metadata.Version), false
}

// wingetPackage locates the WinGet package directory containing exe, or returns empty.
func wingetPackage(exe string) string {
	prefix := strings.ToLower(WinGetID) + "_"
	for dir := filepath.Dir(exe); exe != ""; dir = filepath.Dir(dir) {
		if strings.HasPrefix(strings.ToLower(filepath.Base(dir)), prefix) {
			return dir
		}
		if filepath.Dir(dir) == dir {
			return ""
		}
	}
	return ""
}

// winget inspects WinGet's package directory, Uninstall registry entry, and PATH link.
func (i Install) winget() Held {
	h := Held{By: stewardOf(WinGet), Folder: wingetPackage(i.Program), Command: command(i.Program)}
	if h.Folder != "" {
		var found bool
		h.Record, h.Version, h.Machine, found = wingetEntry(filepath.Base(h.Folder))
		if !found {
			h.Lost = true
			local := os.Getenv("LOCALAPPDATA")
			h.Machine = local == "" || !strings.HasPrefix(strings.ToLower(h.Folder), strings.ToLower(filepath.Clean(local))+`\`)
		}
	}
	scope, elevated := "", ""
	if h.Machine {
		scope, elevated = " --scope machine", " in a shell run as administrator"
	}
	h.Repair = "Reinstall with winget install --id " + WinGetID + " --exact --force" + scope + elevated + ", " + closed
	return h
}

// command returns the PATH entry for icebath if it resolves to program, or empty.
func command(program string) string {
	found, err := exec.LookPath("icebath")
	if err != nil || program == "" {
		return ""
	}
	if abs, err := filepath.Abs(found); err == nil {
		found = abs
	}
	if folded(found) == folded(program) {
		return found
	}
	return ""
}
