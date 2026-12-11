package install

import (
	"bufio"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// PyPI package and distribution metadata prefix.
const (
	PyPIName  = "icebath-cli"
	pypiFiles = "icebath_cli"
)

// Python installer tool names.
const (
	pipx   = "pipx"
	uvTool = "uv tool"
	uvPip  = "uv"
	pip    = "pip"
)

// Patterns extracting Python minor versions from environment paths and pyvenv.cfg.
var (
	libPython     = regexp.MustCompile(`^python(3\.[0-9]+)$`)
	versionFolder = regexp.MustCompile(`^(3\.[0-9]+)$`)
	windowsPython = regexp.MustCompile(`(?i)^python3([0-9]+)$`)
	venvVersion   = regexp.MustCompile(`^version(?:_info)?\s*=\s*(3\.[0-9]+)`)
)

// python describes the Python environment containing an installed icebath wheel.
type python struct {
	// Environment root prefix (venv, user base, or system prefix).
	prefix string
	// Path to the .dist-info directory and recorded version.
	record, version string
	// Installer tool (pipx, uv tool, uv, or pip).
	tool string
	// Flags distinguishing virtualenvs and user-level installs from system installs.
	venv, user bool
	// Detected Python version (for example 3.12), or empty if unknown.
	python string
}

// pythonOf locates the Python environment owning exe, checking local script dirs and copied pipx/uv tool binaries.
func pythonOf(exe string) (python, bool) {
	if exe == "" {
		return python{}, false
	}
	if p, ok := recorded(filepath.Dir(filepath.Dir(exe)), exe); ok {
		return p, true
	}
	return copied(exe)
}

// siteFolders returns candidate site-packages and dist-packages directories under prefix.
func siteFolders(prefix string) []string {
	var out []string
	for _, pattern := range []string{"lib/python3*/site-packages", "lib/python3*/dist-packages", "lib/python3/dist-packages",
		"lib/python/site-packages", "Lib/site-packages", "site-packages"} {
		matches, _ := filepath.Glob(filepath.Join(prefix, filepath.FromSlash(pattern)))
		out = append(out, matches...)
	}
	return out
}

// recorded inspects .dist-info records under prefix to find the wheel owning exe.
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

// lists reports whether the RECORD file inside info lists exe.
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
	if err := lines.Err(); err != nil {
		log.Debug().Err(err).Str("record", filepath.Join(info, "RECORD")).Msg("Failed to read the package record to its end")
	}
	return false
}

// pythonVersion extracts the Python version from site path, prefix name, or pyvenv.cfg.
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

// installer determines whether the wheel was installed via pipx, uv, or pip.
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

// toolEnvironments returns candidate pipx and uv tool virtualenv paths for icebath-cli.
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

// toolBins returns candidate pipx and uv tool binary directories.
func toolBins() []string {
	out := []string{os.Getenv("PIPX_BIN_DIR"), os.Getenv("UV_TOOL_BIN_DIR"), os.Getenv("XDG_BIN_HOME")}
	if home, err := os.UserHomeDir(); err == nil {
		out = append(out, filepath.Join(home, ".local", "bin"))
	}
	return out
}

// copied checks if exe is a copied launcher from a pipx or uv tool virtualenv.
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

// sameBytes reports whether files a and b have identical SHA-256 digests.
func sameBytes(a, b string) bool {
	one, err := fsx.Digest(a)
	if err != nil {
		return false
	}
	two, err := fsx.Digest(b)
	return err == nil && one == two
}

// pipCommand returns the python -m pip invocation for this environment.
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

// interpreter returns the virtualenv Python executable path, or empty for non-venvs.
func (p python) interpreter() string {
	switch {
	case !p.venv:
		return ""
	case runtime.GOOS == "windows":
		return filepath.Join(p.prefix, "Scripts", "python.exe")
	}
	return filepath.Join(p.prefix, "bin", "python")
}

// typed formats command with elevation (sudo/admin) if system-wide and Windows close instructions.
func (p python) typed(command string) string {
	if !p.venv && !p.user && p.tool == pip && !proc.Termux() {
		if runtime.GOOS == "windows" {
			command += " from an administrator terminal"
		} else {
			command = "sudo " + command
		}
	}
	if runtime.GOOS == "windows" {
		return command + ", " + closed
	}
	return command + "."
}

// updating returns full update instructions for this Python environment.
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

// removal returns a brief explanation and uninstall command for this Python environment.
func (p python) removal() string {
	switch p.tool {
	case pipx:
		return removedBy("pipx", "pipx uninstall "+PyPIName, false)
	case uvTool:
		return removedBy("uv", "uv tool uninstall "+PyPIName, false)
	case uvPip:
		return removedBy("uv", "uv pip uninstall --python "+p.prefix+" "+PyPIName, false)
	}
	command := p.pipCommand() + " uninstall " + PyPIName
	system := !p.venv && !p.user && p.tool == pip && !proc.Termux()
	if system && runtime.GOOS != "windows" {
		command = "sudo " + command
	}
	return removedBy(p.tool, command, system && runtime.GOOS == "windows")
}

// repair returns instructions to reinstall the package into this Python environment.
func (p python) repair() string {
	switch p.tool {
	case pipx:
		return "Recreate the environment with " + p.typed("pipx reinstall "+PyPIName)
	case uvTool:
		return "Recreate the environment with " + p.typed("uv tool install --force "+PyPIName)
	case uvPip:
		return "Reinstall with " + p.typed("uv pip install --reinstall --python "+p.prefix+" "+PyPIName)
	}
	user := ""
	if p.user {
		user = " --user"
	}
	return "Reinstall with " + p.typed(p.pipCommand()+" install"+user+" --force-reinstall "+PyPIName)
}

// pythonHeld returns Held metadata for a Python-packaged installation, flagging missing virtualenv interpreters.
func (i Install) pythonHeld() Held {
	p, ok := pythonOf(i.Program)
	if !ok {
		return Held{By: pip, Folder: filepath.Dir(i.Program), Lost: true, Command: command(i.Program),
			Repair: "Reinstall with pipx install --force " + PyPIName + "."}
	}
	h := Held{By: p.tool, Folder: p.prefix, Version: p.version, Machine: !p.venv && !p.user, Record: p.record, Command: command(i.Program),
		Repair: p.repair()}
	if python := p.interpreter(); python != "" && !fsx.Exists(python) {
		h.Unusable = "The Python interpreter for " + p.prefix + " is missing, so " + p.tool + " cannot update or remove icebath until the " +
			"environment is recreated."
	}
	return h
}
