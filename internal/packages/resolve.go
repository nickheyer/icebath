package packages

import (
	"cmp"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Found says how a command was found.
type Found int

const (
	FoundMissing Found = iota
	// Given as an absolute path to an executable file.
	FoundExplicit
	// Found on the PATH searched.
	FoundPath
	// Found in the managed program store.
	FoundStore
	// Found in a directory where tools install outside PATH.
	FoundKnownDir
)

// Candidate is one place checked for a command, in lookup order.
type Candidate struct {
	// Executable path, or the path or name checked when absent.
	Value string
	// Where it was checked: explicit, PATH, store, or known_dir:<directory>.
	Source  string
	Present bool
	// Reason a present file is not used, such as an app execution alias without its package.
	Excluded string
}

// usable reports whether the candidate is present and not excluded.
func (c Candidate) usable() bool { return c.Present && c.Excluded == "" }

// Resolution records how a command resolved and every candidate checked, in lookup order.
type Resolution struct {
	Found      Found
	Candidates []Candidate
	// Managed program whose store copy was checked, or "" when no program provides the command.
	Program string
}

// Path returns the first usable candidate's path, or "" when the command is missing.
func (r Resolution) Path() string {
	if i := slices.IndexFunc(r.Candidates, Candidate.usable); i >= 0 {
		return r.Candidates[i].Value
	}
	return ""
}

// settle sets Found from the first usable candidate.
func (r *Resolution) settle() {
	r.Found = FoundMissing
	if i := slices.IndexFunc(r.Candidates, Candidate.usable); i >= 0 {
		switch source := r.Candidates[i].Source; {
		case source == "explicit":
			r.Found = FoundExplicit
		case source == "PATH":
			r.Found = FoundPath
		case source == "store":
			r.Found = FoundStore
		default:
			r.Found = FoundKnownDir
		}
	}
}

// LocateCommand finds name on path, then in knownDirs, recording every candidate in lookup order. It reads only file metadata: it
// never opens a file, starts a process, or connects. A name containing a path separator is trusted only as an absolute path.
func LocateCommand(name, path string, knownDirs []string) Resolution {
	name = strings.TrimSpace(name)
	var r Resolution
	if strings.ContainsAny(name, `/\`) {
		expanded := expandDir(name)
		var found string
		if filepath.IsAbs(expanded) {
			found = Which(expanded, "")
		}
		r.Candidates = windowsApp(Candidate{Value: cmp.Or(found, expanded), Source: "explicit", Present: found != ""}, os.Getenv)
		r.settle()
		return r
	}
	r.Candidates = append(r.Candidates, locateOnPath(name, path, os.Getenv)...)
	for _, dir := range knownDirs {
		expanded := expandDir(dir)
		found := Which(filepath.Join(expanded, name), "")
		r.Candidates = append(r.Candidates, windowsApp(Candidate{Value: cmp.Or(found, filepath.Join(expanded, name)),
			Source: "known_dir:" + dir, Present: found != ""}, os.Getenv)...)
	}
	r.settle()
	return r
}

// expandDir expands a leading ~ and environment variables ($X, ${X} and %X% on Windows) in a known directory.
func expandDir(dir string) string {
	if dir == "~" || strings.HasPrefix(dir, "~/") || strings.HasPrefix(dir, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			dir = filepath.Join(home, dir[min(len(dir), 2):])
		}
	}
	if runtime.GOOS == "windows" {
		for {
			start := strings.Index(dir, "%")
			end := -1
			if start >= 0 {
				end = strings.Index(dir[start+1:], "%")
			}
			if start < 0 || end < 0 {
				break
			}
			key := dir[start+1 : start+1+end]
			dir = dir[:start] + os.Getenv(key) + dir[start+2+end:]
		}
	}
	return filepath.FromSlash(os.ExpandEnv(dir))
}

// Directories where tools install outside PATH, grouped by the ecosystem that owns them. Each table is empty on an operating system
// where the ecosystem does not install there, so callers compose tables without OS branches.

// HomebrewDirs returns Homebrew's binary directories on macOS.
func HomebrewDirs() []string {
	if runtime.GOOS == "darwin" {
		return []string{"/opt/homebrew/bin", "/usr/local/bin"}
	}
	return nil
}

// UserLocalBin returns the per-user binary directory pip, pipx, uv tool, and installers use.
func UserLocalBin() []string {
	if runtime.GOOS == "windows" {
		return []string{"%USERPROFILE%/.local/bin"}
	}
	return []string{"~/.local/bin"}
}

// RustToolDirs returns where cargo installs binaries.
func RustToolDirs() []string {
	if runtime.GOOS == "windows" {
		return []string{"%USERPROFILE%/.cargo/bin"}
	}
	return []string{"~/.cargo/bin"}
}

// NodeToolDirs returns where npm global installs, bun, and Volta put binaries.
func NodeToolDirs() []string {
	if runtime.GOOS == "windows" {
		return []string{"%APPDATA%/npm", "%USERPROFILE%/.bun/bin", "%LOCALAPPDATA%/Volta/bin"}
	}
	return []string{"~/.npm-global/bin", "~/.bun/bin", "~/.volta/bin"}
}

// IcebathDirs returns the folders icebath links program commands into, for this user and machine-wide.
func IcebathDirs() []string {
	return slices.DeleteFunc(slices.Compact([]string{install.Bin(false), install.Bin(true)}), func(dir string) bool { return dir == "" })
}

// WindowsUserProgramDirs returns per-user program, Scoop, and WinGet link directories on Windows.
func WindowsUserProgramDirs() []string {
	if runtime.GOOS != "windows" {
		return nil
	}
	return []string{"%LOCALAPPDATA%/Programs", "%USERPROFILE%/scoop/shims", "%LOCALAPPDATA%/Microsoft/WinGet/Links"}
}

// VisualStudioInstallerDirs returns where the Visual Studio installer puts vswhere.exe, which is never on PATH.
func VisualStudioInstallerDirs() []string {
	if runtime.GOOS == "windows" {
		return []string{"%ProgramFiles(x86)%/Microsoft Visual Studio/Installer"}
	}
	return nil
}

// MacApplicationDirs returns the macOS application folders.
func MacApplicationDirs() []string {
	if runtime.GOOS == "darwin" {
		return []string{"/Applications", "~/Applications"}
	}
	return nil
}

// FlatpakExportDirs returns where Flatpak links each installed app's launcher, system-wide then per user.
func FlatpakExportDirs() []string {
	if runtime.GOOS == "linux" {
		return []string{"/var/lib/flatpak/exports/bin", "~/.local/share/flatpak/exports/bin"}
	}
	return nil
}

// SnapBinDirs returns where snapd links snap commands.
func SnapBinDirs() []string {
	if runtime.GOOS == "linux" {
		return []string{"/snap/bin"}
	}
	return nil
}

// ToolDirs returns every directory where command-line tools install outside PATH on this operating system, in lookup order.
func ToolDirs() []string {
	return slices.Concat(IcebathDirs(), UserLocalBin(), HomebrewDirs(), RustToolDirs(), NodeToolDirs(), WindowsUserProgramDirs(),
		SnapBinDirs(), FlatpakExportDirs())
}

// vswhere returns the path of the Visual Studio locator, or "" when the installer is absent.
func vswhere() string {
	for _, dir := range VisualStudioInstallerDirs() {
		if path := filepath.Join(expandDir(dir), "vswhere.exe"); fsx.IsFile(path) {
			return path
		}
	}
	return ""
}

// Resolve reports where command resolves for the profile: an absolute path as given, then the profile PATH, then the managed store
// copy of program (by default the program whose binary has the command's name), then the directories where tools install outside
// PATH. Every place checked is recorded in order, and nothing is installed or started.
func (h *Packages) Resolve(cfg *config.Config, command, program string) (Resolution, error) {
	command = strings.TrimSpace(command)
	if command == "" {
		return Resolution{}, invalid("Give a command to resolve.")
	}
	env := h.spawned(cfg)
	located := LocateCommand(command, env[pathKey(env)], nil)
	if located.Found == FoundExplicit || strings.ContainsAny(command, `/\`) {
		return located, nil
	}
	r := Resolution{Candidates: located.Candidates}
	target := CurrentTarget()
	if program == "" {
		program = h.programFor(command, target)
	}
	if program != "" {
		p, err := h.Package(program)
		if err != nil {
			return Resolution{}, err
		}
		r.Program = p.Name
		store := Candidate{Value: program, Source: "store"}
		if loc, err := h.located(p, h.lock(), target, locating{outdated: true}); err == nil && loc != nil {
			entry := loc.entry(p.Name)
			store.Value = entry
			if bin := p.binary(entry, target); bin != "" && strings.EqualFold(strings.TrimSuffix(filepath.Base(bin), filepath.Ext(bin)),
				strings.TrimSuffix(command, filepath.Ext(command))) {
				store.Value, store.Present = bin, fsx.IsFile(bin)
			} else if found := Which(command, strings.Join(loc.facts.env(p.Name, loc.store.root).Path, string(os.PathListSeparator))); found != "" {
				store.Value, store.Present = found, true
			}
		}
		r.Candidates = append(r.Candidates, store)
	}
	r.Candidates = append(r.Candidates, LocateCommand(command, "", ToolDirs()).Candidates[1:]...)
	r.settle()
	return r, nil
}

// programFor returns the registered program whose commands include command on target, or "".
func (h *Packages) programFor(command, target string) string {
	command = strings.TrimSuffix(command, filepath.Ext(command))
	for _, name := range h.Names() {
		p, _ := h.Package(name)
		if p.Internal && name != UV {
			continue
		}
		if slices.ContainsFunc(p.commands(target), func(c string) bool { return strings.EqualFold(c, command) }) {
			return name
		}
	}
	return ""
}

// fullNameFields counts the fields of a Windows app package full name: <Name>_<Version>_<Architecture>_<ResourceId>_<PublisherId>,
// where only the resource id may be empty.
const fullNameFields = 5

// ntComponents splits a Windows path into its drive and components, keeping their spelling.
func ntComponents(path string) []string {
	path = strings.ReplaceAll(path, "/", `\`)
	drive := ""
	if len(path) >= 2 && path[1] == ':' {
		drive, path = path[:2], path[2:]
	}
	parts := []string{drive}
	for _, part := range strings.Split(path, `\`) {
		switch part {
		case "", ".":
		case "..":
			if len(parts) > 1 {
				parts = parts[:len(parts)-1]
			}
		default:
			parts = append(parts, part)
		}
	}
	return parts
}

// folded returns components case-folded for comparison, the way Windows compares paths.
func folded(parts []string) []string {
	out := make([]string, len(parts))
	for i, part := range parts {
		out[i] = strings.ToLower(part)
	}
	return out
}

// isFullName reports whether name has the shape of a Windows app package full name.
func isFullName(name string) bool {
	fields := strings.Split(name, "_")
	return len(fields) == fullNameFields && fields[0] != "" && fields[1] != "" && fields[2] != "" && fields[4] != ""
}

// PackageFullName returns the Windows app package full name when path lies inside an installed package's folder, or "". The folder
// is <ProgramFiles>\WindowsApps\<full name> (ProgramW6432 too, for a 32-bit caller), or <drive>:\WindowsApps\<full name> when
// new apps were moved to another drive. getenv supplies the environment the caller means, so the rules hold on every host.
func PackageFullName(path string, getenv func(string) string) string {
	spelled := ntComponents(path)
	parts := folded(spelled)
	var roots [][]string
	for _, key := range []string{"ProgramW6432", "ProgramFiles"} {
		if dir := getenv(key); dir != "" {
			roots = append(roots, folded(ntComponents(dir+`\WindowsApps`)))
		}
	}
	if len(parts) > 2 && parts[1] == "windowsapps" && parts[0] != "" {
		roots = append(roots, parts[:2])
	}
	for _, root := range roots {
		if len(parts) > len(root)+1 && slices.Equal(parts[:len(root)], root) {
			if name := spelled[len(root)]; isFullName(name) {
				return name
			}
			return ""
		}
	}
	return ""
}

// PackageFamilyName returns <Name>_<PublisherId>, the first and last fields of a package full name.
func PackageFamilyName(fullName string) string {
	fields := strings.Split(fullName, "_")
	return fields[0] + "_" + fields[len(fields)-1]
}

// AppExecutionAlias returns where Windows exposes <alias>.exe for a package: its per-package folder WindowsApps\<family name>, which
// only that package's aliases occupy. The shared WindowsApps\<alias>.exe is never used, because whichever package claims the name
// last owns it. It returns "" without LOCALAPPDATA.
func AppExecutionAlias(alias, fullName string, getenv func(string) string) string {
	local := strings.TrimSpace(getenv("LOCALAPPDATA"))
	if local == "" {
		return ""
	}
	return strings.Join([]string{strings.TrimRight(local, `\/`), "Microsoft", "WindowsApps", PackageFamilyName(fullName), alias + ".exe"}, `\`)
}

// aliasFolder reports whether path lies in the user's app execution alias folder, LOCALAPPDATA\Microsoft\WindowsApps.
func aliasFolder(path string, getenv func(string) string) bool {
	local := getenv("LOCALAPPDATA")
	if local == "" {
		return false
	}
	root := folded(ntComponents(local + `\Microsoft\WindowsApps`))
	parts := folded(ntComponents(path))
	return len(parts) > len(root) && slices.Equal(parts[:len(root)], root)
}

// locateOnPath checks PATH directories in order, continuing past any Windows candidate excluded without a usable app execution alias.
func locateOnPath(name, path string, getenv func(string) string) []Candidate {
	var out []Candidate
	seen := map[string]bool{}
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			continue
		}
		hit := Which(filepath.Join(dir, name), "")
		if hit == "" {
			continue
		}
		key := hit
		if runtime.GOOS == "windows" {
			key = strings.ToLower(hit)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		checked := windowsApp(Candidate{Value: hit, Source: "PATH", Present: true}, getenv)
		out = append(out, checked...)
		if slices.ContainsFunc(checked, Candidate.usable) {
			return out
		}
	}
	if len(out) == 0 {
		return []Candidate{{Value: name, Source: "PATH"}}
	}
	return out
}

// windowsApp marks a present Windows candidate that Windows will not run as found: a file inside an installed app package's folder,
// which only the package's app execution alias starts with the package identity, or an ordinary file in the alias folder, which
// would run without it. The package's own alias follows as a further candidate. Other candidates pass through.
func windowsApp(c Candidate, getenv func(string) string) []Candidate {
	if runtime.GOOS != "windows" {
		return []Candidate{c}
	}
	if full := PackageFullName(c.Value, getenv); full != "" {
		name := filepath.Base(c.Value)
		alias := AppExecutionAlias(strings.TrimSuffix(name, filepath.Ext(name)), full, getenv)
		if !c.Present {
			if alias != "" && AliasPresent(alias) {
				return []Candidate{c, {Value: alias, Source: "known_dir:%LOCALAPPDATA%/Microsoft/WindowsApps/" + PackageFamilyName(full),
					Present: true}}
			}
			return []Candidate{c}
		}
		c.Excluded = "it is inside the Windows app package " + full + ", which starts only through its app execution alias"
		if alias == "" {
			return []Candidate{c}
		}
		return []Candidate{c, {Value: alias, Source: "known_dir:%LOCALAPPDATA%/Microsoft/WindowsApps/" + PackageFamilyName(full),
			Present: AliasPresent(alias)}}
	}
	if !c.Present {
		return []Candidate{c}
	}
	if aliasFolder(c.Value, getenv) && !AliasPresent(c.Value) {
		c.Excluded = "it is an ordinary file in the app execution alias folder and would run without its package's identity"
	}
	return []Candidate{c}
}
