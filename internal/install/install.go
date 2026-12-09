// How icebath came onto a computer and what marks it: the stamp an installer writes into the folder it made for the program, the package
// managers, images and source checkouts that own a program instead, and the PATH lines and the Windows environment an install sets
package install

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// File an installer writes last into the folder it made for the program, which marks that folder as one an installer made: lines of
// name=value, read as data and never sourced, a name given again for each value of a list
const StampName = ".icebath-install"

// How icebath came onto this computer
type Method string

const (
	// The install script, which makes a folder of its own for the program
	Script     Method = "script"
	WinGet     Method = "winget"
	Scoop      Method = "scoop"
	Homebrew   Method = "homebrew"
	Chocolatey Method = "chocolatey"
	Nix        Method = "nix"
	Deb        Method = "dpkg"
	RPM        Method = "rpm"
	Pacman     Method = "pacman"
	APK        Method = "apk"
	Pip        Method = "pip"
	// A container image built from icebath's Dockerfile
	Image Method = "image"
	// Built in a source checkout of icebath
	Checkout Method = "checkout"
	// A build of one commit a developer gave out, which never updates
	Pinned Method = "pinned"
	// A program file nothing placed, such as one built and copied, or one go install put down
	Loose Method = ""
)

// Every method a stamp can name
var methods = []Method{Script, WinGet, Scoop, Homebrew, Chocolatey, Nix, Deb, RPM, Pacman, APK, Pip, Image, Checkout, Pinned}

// What an installer recorded of an install in its stamp
type Stamp struct {
	Method Method
	// Version installed, the 40 hex digit commit it was built from, the repository it came from and the channel of its updates, the first
	// two kept current by an update that put a new program in place
	Version, Commit, Repository, Channel string
	// When the install finished, zero for one that never did
	Completed time.Time
	// Commands it put on the PATH, shell startup files it added the marked PATH line to, Windows user PATH entries it added and user
	// variables it set, and completion files it wrote
	Launchers, RCFiles, UserPath, UserVars, Completions []string
	// Programs the user left out of those the first start of the program installs, such as chromium
	Without []string
	// Key of the Apps and Features entry it registered on Windows, under the current user's Uninstall key
	Apps string
	// Package a package manager holds the program in, as the stamp its package installs names it, such as icebath-bin
	Package string
}

// Names of the stamp's lines
const (
	stampMethod     = "method"
	stampVersion    = "version"
	stampCommit     = "commit"
	stampRepository = "repository"
	stampChannel    = "channel"
	stampCompleted  = "completed"
	stampLauncher   = "launcher"
	stampRC         = "rc"
	stampUserPath   = "userpath"
	stampUserVar    = "uservar"
	stampCompletion = "completion"
	stampWithout    = "without"
	stampApps       = "apps"
	stampPackage    = "package"
)

// Stamp of the folder, false when it has none
func ReadStamp(tree string) (Stamp, bool) {
	f, err := os.Open(filepath.Join(tree, StampName))
	if err != nil {
		return Stamp{}, false
	}
	defer f.Close()
	var stamp Stamp
	lines := bufio.NewScanner(f)
	for lines.Scan() {
		name, value, ok := strings.Cut(strings.TrimSpace(strings.TrimPrefix(lines.Text(), "\xef\xbb\xbf")), "=")
		if !ok || strings.HasPrefix(name, "#") {
			continue
		}
		value = strings.TrimSpace(value)
		switch strings.TrimSpace(name) {
		case stampMethod:
			if method := Method(strings.ToLower(value)); slices.Contains(methods, method) {
				stamp.Method = method
			}
		case stampVersion:
			stamp.Version = value
		case stampCommit:
			stamp.Commit = value
		case stampRepository:
			stamp.Repository = value
		case stampChannel:
			stamp.Channel = value
		case stampCompleted:
			stamp.Completed, _ = time.Parse(time.RFC3339, value)
		case stampLauncher:
			stamp.Launchers = append(stamp.Launchers, value)
		case stampRC:
			stamp.RCFiles = append(stamp.RCFiles, value)
		case stampUserPath:
			stamp.UserPath = append(stamp.UserPath, value)
		case stampUserVar:
			stamp.UserVars = append(stamp.UserVars, value)
		case stampCompletion:
			stamp.Completions = append(stamp.Completions, value)
		case stampWithout:
			stamp.Without = append(stamp.Without, value)
		case stampApps:
			stamp.Apps = value
		case stampPackage:
			stamp.Package = value
		}
	}
	return stamp, true
}

// Writes the stamp into the folder whole, as an installer or an update of the program keeps it
func WriteStamp(tree string, stamp Stamp) error {
	var b strings.Builder
	line := func(name, value string) {
		if value != "" {
			b.WriteString(name + "=" + value + "\n")
		}
	}
	line(stampMethod, string(stamp.Method))
	line(stampPackage, stamp.Package)
	line(stampVersion, stamp.Version)
	line(stampCommit, stamp.Commit)
	line(stampRepository, stamp.Repository)
	line(stampChannel, stamp.Channel)
	for _, list := range []struct {
		name   string
		values []string
	}{{stampLauncher, stamp.Launchers}, {stampRC, stamp.RCFiles}, {stampUserPath, stamp.UserPath}, {stampUserVar, stamp.UserVars},
		{stampCompletion, stamp.Completions}, {stampWithout, stamp.Without}} {
		for _, value := range list.values {
			line(list.name, value)
		}
	}
	line(stampApps, stamp.Apps)
	if !stamp.Completed.IsZero() {
		line(stampCompleted, stamp.Completed.UTC().Format(time.RFC3339))
	}
	return fsx.Write(filepath.Join(tree, StampName), []byte(b.String()), 0o644)
}

// The install of this process: its program, and how it came onto this computer
type Install struct {
	// The running program, links followed, empty when the system can't say, and the id of its install
	Program, ID string
	// Folder an installer made for the program and stamped, the program's or the one above it. Empty for none
	Tree  string
	Stamp Stamp
	// How it came here: the stamp's, otherwise what owns the program, otherwise a checkout, otherwise a loose program
	Method Method
	// Who owns the program when icebath does not, as a user names it, such as Homebrew or a Debian package. Empty when icebath owns it
	Steward string
	// Package the system's package manager holds the program in, for the words of its removal. Empty for none
	Package string
	// Source checkout of icebath the program was built in, empty for none
	Checkout string
}

// The program of this process with its links followed, empty when the system can't say
func program() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return fsx.Resolved(exe)
}

// Id of the install of this process, which every record of an install is named by
func ID() string {
	return IDOf(program())
}

// Id of the install of the program at the path: twelve hex digits of the digest of the folder the program is in, its links followed and,
// where the file system ignores case as on Windows and macOS, in lower case
func IDOf(exe string) string {
	dir := ""
	if exe != "" {
		dir = filepath.Dir(fsx.Resolved(exe))
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		dir = strings.ToLower(dir)
	}
	sum := sha256.Sum256([]byte(dir))
	return hex.EncodeToString(sum[:])[:12]
}

// The install of this process
func Current() Install {
	return Of(program())
}

// The install of the program at the path
func Of(exe string) Install {
	in := Install{Program: exe, ID: IDOf(exe)}
	if exe == "" {
		return in
	}
	dir := filepath.Dir(exe)
	for _, tree := range []string{dir, filepath.Dir(dir)} {
		if stamp, ok := ReadStamp(tree); ok {
			in.Tree, in.Stamp, in.Method, in.Package = tree, stamp, stamp.Method, stamp.Package
			break
		}
	}
	if in.Method == Loose || in.Method == Script {
		if method, pkg := owner(exe); method != Loose {
			in.Method, in.Package = method, pkg
		}
	}
	if in.Method == Loose || in.Method == Checkout {
		if root := checkout(dir); root != "" {
			in.Method, in.Checkout = Checkout, root
		} else if in.Method == Checkout {
			in.Checkout = in.Tree
		}
	}
	in.Steward = stewardOf(in.Method)
	// pip, pipx and uv install the same wheel, so which of them did is read from pip's record of it
	if in.Method == Pip {
		if p, ok := pythonOf(exe); ok {
			in.Steward = p.tool
		}
	}
	return in
}

// Source checkout of icebath at the folder or above it: a go.mod naming the module this program was built from. Empty for none
func checkout(dir string) string {
	info, ok := debug.ReadBuildInfo()
	if !ok || info.Main.Path == "" {
		return ""
	}
	for at := dir; ; at = filepath.Dir(at) {
		if module(filepath.Join(at, "go.mod")) == info.Main.Path {
			return at
		}
		if filepath.Dir(at) == at {
			return ""
		}
	}
}

// Path of the module a go.mod declares, empty for none
func module(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		if fields := strings.Fields(line); len(fields) == 2 && fields[0] == "module" {
			return strings.Trim(fields[1], `"`)
		}
	}
	return ""
}

// Command a user runs to install icebath with the install script on this computer
func Installer() string {
	if runtime.GOOS == "windows" {
		return "irm https://icebath.app | iex"
	}
	return "curl -fsSL https://icebath.app | sh"
}

// Whether icebath removes its own program, which a package manager, an image or a checkout keeps for itself
func (i Install) Owned() bool {
	return i.Program != "" && (i.Method == Script || i.Method == Pinned || i.Method == Loose)
}
