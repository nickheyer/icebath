// Package install detects how icebath was installed, reads installer stamps, and reports package-manager ownership and PATH setup.
package install

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// StampName is the key=value metadata file written by the installer into the install directory (repeated keys represent lists).
const StampName = ".icebath-install"

// Method identifies how icebath was installed.
type Method string

const (
	// Installed by the official install script into a dedicated directory.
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
	// Container image built from icebath's Dockerfile.
	Image Method = "image"
	// Built inside an icebath source checkout.
	Checkout Method = "checkout"
	// Single-commit developer build that does not auto-update.
	Pinned Method = "pinned"
	// Standalone binary placed manually or via go install.
	Loose Method = ""
)

// Valid installation methods that may appear in a stamp file.
var methods = []Method{Script, WinGet, Scoop, Homebrew, Chocolatey, Nix, Deb, RPM, Pacman, APK, Pip, Image, Checkout, Pinned}

// Stamp stores installation metadata recorded by an installer.
type Stamp struct {
	Method Method
	// Installed version, 40-char commit hash, source repository, and update channel.
	Version, Commit, Repository, Channel string
	// Installation completion timestamp, or zero if incomplete.
	Completed time.Time
	// Launchers, shell RC files, Windows user PATH/env entries, and completion files created during installation.
	Launchers, RCFiles, UserPath, UserVars, Completions []string
	// Optional dependencies skipped during installation (such as chromium).
	Without []string
	// Windows HKCU Uninstall registry key registered by the installer.
	Apps string
	// System package name recorded by a packaged install (such as icebath-bin).
	Package string
}

// Stamp file field keys.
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

// ReadStamp loads the install stamp from tree, returning false if missing.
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
	// A stamp that could not be read to its end is not trusted in part.
	if lines.Err() != nil {
		return Stamp{}, false
	}
	return stamp, true
}

// WriteStamp writes stamp atomically into tree.
func WriteStamp(tree string, stamp Stamp) error {
	var b strings.Builder
	line := func(name, value string) {
		if value != "" {
			b.WriteString(name)
			b.WriteByte('=')
			b.WriteString(value)
			b.WriteByte('\n')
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

// Install describes an icebath binary's location, provenance, and installation method.
type Install struct {
	// Resolved binary path (or empty if unknown) and install ID.
	Program, ID string
	// Stamped installation root directory, or empty if unstamped.
	Tree  string
	Stamp Stamp
	// Detected installation method (from stamp, package manager, checkout, or Loose).
	Method Method
	// External package manager or image owning the binary, or empty if self-managed.
	Steward string
	// Package name in the external package manager, if applicable.
	Package string
	// Git checkout directory if built from source, or empty.
	Checkout string
}

// program returns the current process's resolved executable path, or empty if unknown. It is read once: a process runs the binary it
// started from, and a link that an upgrade moves later leads to another installation than the one this process belongs to.
var program = sync.OnceValue(func() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return fsx.Resolved(exe)
})

// ownID is the current process's installation identifier, worked out once from program.
var ownID = sync.OnceValue(func() string { return idOf(program()) })

// ID returns the installation identifier for the current process.
func ID() string {
	return ownID()
}

// IDOf returns a 12-hex-digit hash identifying the resolved installation directory of exe.
func IDOf(exe string) string {
	if exe != "" {
		exe = fsx.Resolved(exe)
	}
	return idOf(exe)
}

// idOf returns the installation identifier for resolved, a path with its links already resolved, and the identifier for an unknown
// path when resolved is empty.
func idOf(resolved string) string {
	dir := ""
	if resolved != "" {
		dir = filepath.Dir(resolved)
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		dir = strings.ToLower(dir)
	}
	sum := sha256.Sum256([]byte(dir))
	return hex.EncodeToString(sum[:])[:12]
}

// Current returns installation details for the running process.
func Current() Install {
	return Of(context.Background(), program())
}

// Program returns the resolved path to the running binary, or empty if unknown. Current reports the same path but also asks the package
// managers about the binary, and Program skips that.
func Program() string {
	return program()
}

// Source returns the source checkout where the running binary was built, or empty if none. Current reports the same checkout. Source
// asks the package managers about the binary only when a checkout surrounds a binary that no stamp names, because any other binary has
// no checkout either way. A canceled ctx ends those queries.
func Source(ctx context.Context) string {
	in := stamped(program())
	switch {
	case in.Program == "", in.Method == Script:
		return ""
	case in.Method == Loose && checkout(filepath.Dir(in.Program)) == "":
		return ""
	}
	in.own(ctx)
	in.checkedOut()
	return in.Checkout
}

// Installation details for the binary at exe, from its install stamp, the package manager or image that owns it, and its source
// checkout. A canceled ctx ends the package manager queries.
func Of(ctx context.Context, exe string) Install {
	in := stamped(exe)
	if exe == "" {
		return in
	}
	in.own(ctx)
	in.checkedOut()
	in.Steward = stewardOf(in.Method)
	// Distinguish between pip, pipx, and uv using pip's dist-info metadata.
	if in.Method == Pip {
		if p, ok := pythonOf(exe); ok {
			in.Steward = p.tool
		}
	}
	return in
}

// stamped returns the binary at exe as the install stamp in its folder or the folder above describes it.
func stamped(exe string) Install {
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
	return in
}

// own adopts the package manager or container image that owns a binary without a stamp or with the install script's stamp.
func (i *Install) own(ctx context.Context) {
	if i.Method != Loose && i.Method != Script {
		return
	}
	if method, pkg := owner(ctx, i.Program); method != Loose {
		i.Method, i.Package = method, pkg
	}
}

// checkedOut finds the source checkout for a binary that nothing owns or that its stamp calls a checkout build. A checkout build with
// no go.mod above it falls back to the stamped folder.
func (i *Install) checkedOut() {
	if i.Method != Loose && i.Method != Checkout {
		return
	}
	if root := checkout(filepath.Dir(i.Program)); root != "" {
		i.Method, i.Checkout = Checkout, root
	} else if i.Method == Checkout {
		i.Checkout = i.Tree
	}
}

// checkout searches dir and parent directories for a go.mod declaring this binary's main module.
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

// module extracts the module path from a go.mod file.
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

// Installer returns the shell command to run the official installer on this OS.
func Installer() string {
	if runtime.GOOS == "windows" {
		return "irm https://icebath.app | iex"
	}
	return "curl -fsSL https://icebath.app | sh"
}

// Owned reports whether icebath manages and can remove its own binary.
func (i Install) Owned() bool {
	return i.Program != "" && (i.Method == Script || i.Method == Pinned || i.Method == Loose)
}
