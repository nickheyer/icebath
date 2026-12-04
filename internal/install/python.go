package install

import (
	"bufio"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Name icebath is published under on PyPI, and the name its files carry in a Python environment
const (
	PyPIName  = "icebath-cli"
	pypiFiles = "icebath_cli"
)

// Programs that install a wheel, as a user names them
const (
	pipx   = "pipx"
	uvTool = "uv tool"
	uvPip  = "uv"
	pip    = "pip"
)

// Version of Python a folder of an environment names: python3.12 of lib, 3.12 of a macOS user base, Python312 of Windows
var (
	libPython     = regexp.MustCompile(`^python(3\.[0-9]+)$`)
	versionFolder = regexp.MustCompile(`^(3\.[0-9]+)$`)
	windowsPython = regexp.MustCompile(`(?i)^python3([0-9]+)$`)
	venvVersion   = regexp.MustCompile(`^version(?:_info)?\s*=\s*(3\.[0-9]+)`)
)

// The Python environment pip, pipx or uv installed the wheel of icebath into, read from pip's own record of it
type python struct {
	// Folder of the environment: a virtual environment, the base of the user's packages or the system's prefix
	prefix string
	// Record of the installed wheel, its dist-info folder, and the version it names
	record, version string
	// Program that installed it: pipx, uv as a tool or into an environment, or pip
	tool string
	// The environment is a virtual one, otherwise the user's own or the system's
	venv, user bool
	// Version of Python of the environment, such as 3.12; empty when it names none
	python string
}

// The Python environment whose record names the program, false for a program no wheel installed: the environment whose scripts folder the
// program is in, otherwise, for a copy pipx or uv made in its folder on PATH, the environment of pipx or uv whose program it is a copy of
func pythonOf(exe string) (python, bool) {
	if exe == "" {
		return python{}, false
	}
	if p, ok := recorded(filepath.Dir(filepath.Dir(exe)), exe); ok {
		return p, true
	}
	return copied(exe)
}

// Site folders of an environment: lib/python3.X/site-packages and Debian's dist-packages, a macOS user base's lib/python/site-packages,
// Windows' Lib\site-packages and the site-packages of a Windows user base
func siteFolders(prefix string) []string {
	var out []string
	for _, pattern := range []string{"lib/python3*/site-packages", "lib/python3*/dist-packages", "lib/python3/dist-packages",
		"lib/python/site-packages", "Lib/site-packages", "site-packages"} {
		matches, _ := filepath.Glob(filepath.Join(prefix, filepath.FromSlash(pattern)))
		out = append(out, matches...)
	}
	return out
}

// The record in a site folder of the environment that names the program, and what it says
func recorded(prefix, exe string) (python, bool) {
	for _, site := range siteFolders(prefix) {
		infos, _ := filepath.Glob(filepath.Join(site, pypiFiles+"-*.dist-info"))
		for _, info := range infos {
			if !lists(info, site, exe) {
				continue
			}
			p := python{prefix: prefix, record: info, venv: fsx.IsFile(filepath.Join(prefix, "pyvenv.cfg")),
				version: strings.TrimSuffix(strings.TrimPrefix(filepath.Base(info), pypiFiles+"-"), ".dist-info")}
			if home, err := os.UserHomeDir(); err == nil && !p.venv {
				p.user = fsx.Within(prefix, home)
			}
			p.python = pythonVersion(prefix, site)
			p.tool = installer(prefix, info)
			return p, true
		}
	}
	return python{}, false
}

// Whether the RECORD of the dist-info names the program, each path of it relative to the site folder
func lists(info, site, exe string) bool {
	f, err := os.Open(filepath.Join(info, "RECORD"))
	if err != nil {
		return false
	}
	defer f.Close()
	want := folded(exe)
	lines := bufio.NewScanner(f)
	for lines.Scan() {
		path, _, _ := strings.Cut(lines.Text(), ",")
		if path = strings.Trim(path, `"`); path == "" {
			continue
		}
		if folded(filepath.Join(site, filepath.FromSlash(path))) == want {
			return true
		}
	}
	return false
}

// Version of Python of the environment, as its site folder, its own folder or its pyvenv.cfg names it. Empty when none does
func pythonVersion(prefix, site string) string {
	if m := libPython.FindStringSubmatch(filepath.Base(filepath.Dir(site))); m != nil {
		return m[1]
	}
	if m := versionFolder.FindStringSubmatch(filepath.Base(prefix)); m != nil {
		return m[1]
	}
	if m := windowsPython.FindStringSubmatch(filepath.Base(prefix)); m != nil {
		return "3." + m[1]
	}
	if data, err := os.ReadFile(filepath.Join(prefix, "pyvenv.cfg")); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if m := venvVersion.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
				return m[1]
			}
		}
	}
	return ""
}

// Program that installed the wheel: pipx and uv by the folders they keep their environments in, otherwise the installer pip's record names
func installer(prefix, info string) string {
	slashed := strings.ToLower(filepath.ToSlash(prefix))
	switch {
	case strings.Contains(slashed, "/pipx/venvs/"):
		return pipx
	case strings.Contains(slashed, "/uv/tools/") || strings.Contains(slashed, "/uv/data/tools/"):
		return uvTool
	}
	data, err := os.ReadFile(filepath.Join(info, "INSTALLER"))
	if err != nil {
		return pip
	}
	switch name := strings.ToLower(strings.TrimSpace(string(data))); name {
	case "", pip:
		return pip
	case "uv":
		return uvPip
	default:
		return name
	}
}

// Environments pipx and uv keep icebath-cli in, which put their programs in a folder on PATH, copied where links can't be made
func toolEnvironments() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	var out []string
	for _, root := range []string{os.Getenv("PIPX_HOME"), filepath.Join(home, ".local", "share", "pipx"), filepath.Join(home, ".local", "pipx"),
		filepath.Join(home, "pipx"), filepath.Join(home, "Library", "Application Support", "pipx")} {
		if filepath.IsAbs(root) {
			out = append(out, filepath.Join(root, "venvs", PyPIName))
		}
	}
	data := os.Getenv("XDG_DATA_HOME")
	if !filepath.IsAbs(data) {
		data = filepath.Join(home, ".local", "share")
	}
	for _, root := range []string{os.Getenv("UV_TOOL_DIR"), filepath.Join(data, "uv", "tools"), filepath.Join(os.Getenv("APPDATA"), "uv", "data", "tools")} {
		if filepath.IsAbs(root) {
			out = append(out, filepath.Join(root, PyPIName))
		}
	}
	return out
}

// Folders pipx and uv put the commands of their environments in
func toolBins() []string {
	out := []string{os.Getenv("PIPX_BIN_DIR"), os.Getenv("UV_TOOL_BIN_DIR"), os.Getenv("XDG_BIN_HOME")}
	if home, err := os.UserHomeDir(); err == nil {
		out = append(out, filepath.Join(home, ".local", "bin"))
	}
	return out
}

// The environment of pipx or uv whose program the program is a copy of, which they make in their folder on PATH where they can't link
func copied(exe string) (python, bool) {
	dir := folded(filepath.Dir(exe))
	onPath := false
	for _, bin := range toolBins() {
		if filepath.IsAbs(bin) && folded(bin) == dir {
			onPath = true
		}
	}
	info, err := os.Stat(exe)
	if !onPath || err != nil {
		return python{}, false
	}
	for _, env := range toolEnvironments() {
		for _, inside := range []string{filepath.Join(env, "bin", filepath.Base(exe)), filepath.Join(env, "Scripts", filepath.Base(exe))} {
			other, err := os.Stat(inside)
			if err != nil || other.Size() != info.Size() || !sameBytes(inside, exe) {
				continue
			}
			if p, ok := recorded(env, inside); ok {
				return p, true
			}
		}
	}
	return python{}, false
}

// Whether two files hold the same bytes, by their digests
func sameBytes(a, b string) bool {
	one, err := fsx.Digest(a)
	if err != nil {
		return false
	}
	two, err := fsx.Digest(b)
	return err == nil && one == two
}

// Command that runs the pip of the environment, as a user types it: its own Python for a virtual one, the Python of its version for the
// user's or the system's
func (p python) pipCommand() string {
	switch {
	case p.venv && runtime.GOOS == "windows":
		return filepath.Join(p.prefix, "Scripts", "python.exe") + " -m pip"
	case p.venv:
		return filepath.Join(p.prefix, "bin", "python") + " -m pip"
	case runtime.GOOS == "windows" && p.python != "":
		return "py -" + p.python + " -m pip"
	case runtime.GOOS == "windows":
		return "py -m pip"
	case p.python != "":
		return "python" + p.python + " -m pip"
	}
	return "python3 -m pip"
}

// Python a virtual environment was made with, empty for an environment that is no virtual one
func (p python) interpreter() string {
	switch {
	case !p.venv:
		return ""
	case runtime.GOOS == "windows":
		return filepath.Join(p.prefix, "Scripts", "python.exe")
	}
	return filepath.Join(p.prefix, "bin", "python")
}

// The command with what it runs in: an administrator's terminal or sudo for the system's packages, nothing more for the user's or an
// environment's, and on Windows the wait for icebath to close, which Windows keeps a running program from being replaced or removed in
func (p python) typed(command string) string {
	if !p.venv && !p.user && p.tool == pip && !proc.Termux() {
		if runtime.GOOS == "windows" {
			command += " in a terminal run as administrator"
		} else {
			command = "sudo " + command
		}
	}
	if runtime.GOOS == "windows" {
		return command + ", " + closed
	}
	return command + "."
}

// Words of what updates the program, whole sentences with the command of the tool that installed it
func (p python) updating() string {
	switch p.tool {
	case pipx:
		return "pipx installed icebath, so update it with " + p.typed("pipx upgrade "+PyPIName)
	case uvTool:
		return "uv installed icebath as a tool, so update it with " + p.typed("uv tool upgrade "+PyPIName)
	case uvPip:
		return "uv installed icebath into the Python environment at " + p.prefix + ", so update it with " +
			p.typed("uv pip install --upgrade --python "+p.prefix+" "+PyPIName)
	}
	switch {
	case p.venv:
		return p.tool + " installed icebath into the Python environment at " + p.prefix + ", so update it with " +
			p.typed(p.pipCommand()+" install --upgrade "+PyPIName)
	case p.user:
		return p.tool + " installed icebath for this user, so update it with " + p.typed(p.pipCommand()+" install --user --upgrade "+PyPIName)
	}
	return p.tool + " installed icebath for every user, so update it with " + p.typed(p.pipCommand()+" install --upgrade "+PyPIName)
}

// Words of what removes the program, whole sentences with the command of the tool that installed it
func (p python) removal() string {
	switch p.tool {
	case pipx:
		return "pipx installed icebath, so remove it with " + p.typed("pipx uninstall "+PyPIName)
	case uvTool:
		return "uv installed icebath as a tool, so remove it with " + p.typed("uv tool uninstall "+PyPIName)
	case uvPip:
		return "uv installed icebath into the Python environment at " + p.prefix + ", so remove it with " +
			p.typed("uv pip uninstall --python "+p.prefix+" "+PyPIName)
	}
	where := "for every user"
	switch {
	case p.venv:
		where = "into the Python environment at " + p.prefix
	case p.user:
		where = "for this user"
	}
	return p.tool + " installed icebath " + where + ", so remove it with " + p.typed(p.pipCommand()+" uninstall "+PyPIName)
}

// Words of what installs the program into the environment again, whole sentences with the command
func (p python) repair() string {
	switch p.tool {
	case pipx:
		return "Make its environment again with " + p.typed("pipx reinstall "+PyPIName)
	case uvTool:
		return "Make its environment again with " + p.typed("uv tool install --force "+PyPIName)
	case uvPip:
		return "Install it again with " + p.typed("uv pip install --reinstall --python "+p.prefix+" "+PyPIName)
	}
	user := ""
	if p.user {
		user = " --user"
	}
	return "Install it again with " + p.typed(p.pipCommand()+" install"+user+" --force-reinstall "+PyPIName)
}

// What the environment keeps of the program: the environment itself, the version of its record, who it is for, the command on PATH, and
// whether the tool can work on it, which it can't once the Python a virtual environment was made with is gone
func (i Install) pythonHeld() Held {
	p, ok := pythonOf(i.Program)
	if !ok {
		return Held{By: pip, Folder: filepath.Dir(i.Program), Lost: true, Command: command(i.Program),
			Repair: "Install it again with pipx install --force " + PyPIName + "."}
	}
	h := Held{By: p.tool, Folder: p.prefix, Version: p.version, Machine: !p.venv && !p.user, Record: p.record, Command: command(i.Program),
		Repair: p.repair()}
	if python := p.interpreter(); python != "" && !fsx.Exists(python) {
		h.Unusable = "The Python " + p.prefix + " was made with is gone, so " + p.tool + " can't update or remove icebath until the " +
			"environment is made again."
	}
	return h
}
