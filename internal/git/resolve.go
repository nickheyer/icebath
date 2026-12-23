package git

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/packages"
)

// Status classifies a git lookup.
type Status string

const (
	// StatusUsable means the git found can run.
	StatusUsable Status = "usable"
	// StatusMissing means no git is on the PATH searched.
	StatusMissing Status = "missing"
	// StatusStub means the git found is the macOS developer tools placeholder, which opens an install dialog instead of running.
	StatusStub Status = "stub"
)

// Resolution is the outcome of a git lookup: the usable executable, the status, and the path found even when it is a stub.
type Resolution struct {
	Executable string
	Status     Status
	Found      string
}

// Usable reports whether the lookup found a git that can run.
func (r Resolution) Usable() bool { return r.Status == StatusUsable && r.Executable != "" }

// ErrStub reports that git would launch the macOS developer tools placeholder; no git process is started.
var ErrStub = errors.New("Git is not installed: /usr/bin/git is the macOS developer tools placeholder. " +
	"Install the Command Line Tools with xcode-select --install, then try again.")

// defaultPath is the search path a POSIX launch uses when the environment it is given has no PATH at all.
const defaultPath = "/bin:/usr/bin"

// searchPath returns env's PATH (the host's when env is nil) with relative entries resolved against cwd, since a child started in
// cwd follows relative entries from there. An env without PATH searches what the launch would: the host's PATH on Windows, whose
// process creation searches the parent's, and the default path on POSIX.
func searchPath(env map[string]string, cwd string) string {
	path := os.Getenv("PATH")
	if env != nil {
		set := false
		for key, value := range env {
			if key == "PATH" || runtime.GOOS == "windows" && strings.EqualFold(key, "PATH") {
				path, set = value, true
			}
		}
		if !set && runtime.GOOS != "windows" {
			path = defaultPath
		}
	}
	if cwd == "" || runtime.GOOS == "windows" {
		return path
	}
	entries := filepath.SplitList(path)
	for i, entry := range entries {
		if entry != "" && !filepath.IsAbs(entry) {
			entries[i] = filepath.Join(cwd, entry)
		}
	}
	return strings.Join(entries, string(os.PathListSeparator))
}

// Inspect finds git on env's PATH (the host's when env is nil), resolving relative entries against cwd, and reports whether it can
// run. Only the macOS developer tools placeholder is refused; any other git, including one installed beside a missing placeholder,
// is usable.
func Inspect(env map[string]string, cwd string) Resolution {
	found := packages.Which("git", searchPath(env, cwd))
	switch {
	case found == "":
		return Resolution{Status: StatusMissing}
	case stubbed(found, env):
		return Resolution{Status: StatusStub, Found: found}
	}
	return Resolution{Executable: found, Status: StatusUsable, Found: found}
}

// Usable reports whether executable can run git, refusing only the macOS developer tools placeholder.
func Usable(executable string, env map[string]string) bool {
	return executable != "" && !stubbed(executable, env)
}

// IsCommand reports whether argv0 names git: bare or path-qualified, or on macOS any path that resolves to the system git.
func IsCommand(argv0, cwd string) bool {
	raw := strings.TrimSpace(argv0)
	if raw == "" {
		return false
	}
	name := filepath.Base(raw)
	if runtime.GOOS == "windows" {
		name = strings.ToLower(name)
		return name == "git" || name == "git.exe"
	}
	if name == "git" {
		return true
	}
	return runtime.GOOS == "darwin" && strings.ContainsRune(raw, '/') && systemGit(relativeTo(raw, cwd))
}

// relativeTo resolves a relative command path against the child's working folder.
func relativeTo(raw, cwd string) string {
	if cwd == "" || runtime.GOOS == "windows" || filepath.IsAbs(raw) {
		return raw
	}
	return filepath.Join(cwd, raw)
}

// UsableCommand reports whether argv0, a bare git or an explicit path, can run without hitting the macOS placeholder. A bare git
// this lookup cannot find is left to the launch to report, since the launch may search a PATH this check does not see.
func UsableCommand(argv0 string, env map[string]string, cwd string) bool {
	raw := strings.TrimSpace(argv0)
	if raw == "" {
		return false
	}
	if strings.ContainsRune(raw, '/') || runtime.GOOS == "windows" && strings.ContainsRune(raw, '\\') {
		return Usable(relativeTo(raw, cwd), env)
	}
	return Inspect(env, cwd).Status != StatusStub
}

// guard refuses to launch the git that exe names when it is the macOS placeholder. A bare name is resolved the way the launch
// would resolve it.
func guard(exe string, env map[string]string) error {
	if runtime.GOOS != "darwin" {
		return nil
	}
	if !strings.ContainsRune(exe, '/') {
		found, err := exec.LookPath(exe)
		if err != nil {
			return nil
		}
		exe = found
	}
	if stubbed(exe, env) {
		return ErrStub
	}
	return nil
}
