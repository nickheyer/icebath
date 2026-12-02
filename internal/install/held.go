package install

import (
	"encoding/xml"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Identifier icebath is published under in the WinGet community repository, which names its package folder and its Apps and Features entry
const WinGetID = "nickheyer.icebath"

// What the package manager holding the program keeps of it, read from its own records
type Held struct {
	// Who keeps it, as Steward names it
	By string
	// Folder it keeps the program in, such as the package folder of WinGet
	Folder string
	// Version it records as installed, empty when it records none to read
	Version string
	// Installed for every user of the computer, so updated and removed by an administrator
	Machine bool
	// Command on the PATH it runs the program by, empty when none leads to the program
	Command string
	// Where it keeps its record of the program, such as the key of an Apps and Features entry; empty when it keeps none to read
	Record string
	// Its record of the program is gone, so it no longer knows the program is there and passes it by when it updates
	Lost bool
	// What makes it know the program again, whole sentences with the command
	Repair string
	// Why it can't update or remove the program now, such as the Python its environment was made with gone; empty when it can
	Unusable string
}

// What the package manager holding the program keeps of it, false for a program none holds or one whose records icebath does not read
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

// Folder of the Chocolatey package the program sits in, lib\icebath of a root of Chocolatey: the one ChocolateyInstall names, or one that
// holds choco.exe; empty for none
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

// What Chocolatey keeps of the program: its package folder, the nuspec there that is its record of the package installed and names its
// version, and the shim it made in its bin folder on the PATH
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
		elevated = " in a terminal run as administrator"
	}
	h.Repair = "Install it again with choco install icebath --force" + elevated + ", " + closed
	return h
}

// Version a nuspec names, and whether the nuspec is missing or names none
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

// Folder of the WinGet package the program sits in: WinGet names it by the package's identifier, an underscore and its source, whatever
// root it keeps packages under; empty for none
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

// What WinGet keeps of the program: its package folder, the Apps and Features entry it wrote under the user's key or the computer's, and the
// link it put in its Links folder on the PATH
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
		scope, elevated = " --scope machine", " in a terminal run as administrator"
	}
	h.Repair = "Install it again with winget install --id " + WinGetID + " --exact --force" + scope + elevated + ", " + closed
	return h
}

// The icebath command a shell finds on the PATH when it runs the program, empty when none does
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
