package tools

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	codeconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/codeexec/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

const windows = runtime.GOOS == "windows"

var (
	// safePrefixes lists the name prefixes that keep a variable in a script's environment
	safePrefixes = []string{"PATH", "HOME", "USER", "LANG", "LC_", "TERM", "TMPDIR", "TMP", "TEMP", "SHELL", "LOGNAME", "XDG_", "PYTHONPATH",
		"VIRTUAL_ENV", "CONDA"}
	// icebathKept lists the icebath variables that a script keeps by exact name
	icebathKept = []string{"ICEBATH_HOME", "ICEBATH_PROFILE", "ICEBATH_CONFIG", "ICEBATH_ENV", "ICEBATH_DELEGATED_CHILD_CONTEXT", terminal.LineageEnv}
	// windowsEssential lists the variables that every Windows program needs to start
	windowsEssential = []string{"SYSTEMROOT", "SYSTEMDRIVE", "WINDIR", "COMSPEC", "PATHEXT", "OS", "PROCESSOR_ARCHITECTURE", "NUMBER_OF_PROCESSORS",
		"PUBLIC", "ALLUSERSPROFILE", "PROGRAMDATA", "PROGRAMFILES", "PROGRAMFILES(X86)", "PROGRAMW6432", "APPDATA", "LOCALAPPDATA", "USERPROFILE",
		"USERDOMAIN", "USERNAME", "HOMEDRIVE", "HOMEPATH", "COMPUTERNAME"}
)

// childEnv returns the environment for a script that runs on this machine for the session. It starts from the session environment,
// keeps each variable on the profile's passthrough list, drops every other credential name by tools.SecretEnvName, and then keeps a
// variable with a safe prefix, a toolchain variable that the session's client on this machine sent, an icebath variable from
// icebathKept and, on Windows, an essential Windows variable. The module's socket and token, UTF-8 Python and the staged module first
// on PYTHONPATH go on top.
func (r *registrant) childEnv(call *tools.Call, socket, token, dir string) map[string]string {
	cfg := call.Env.Config
	base := r.host.SessionEnv(cfg, call.SessionID)
	passed := r.host.Passthrough(cfg)
	toolchain := map[string]bool{}
	for name := range call.Env.Client.Tools() {
		toolchain[name] = true
	}
	env := map[string]string{}
	var dropped []string
	for name, value := range base {
		upper := strings.ToUpper(name)
		switch {
		case passed[name]:
			env[name] = value
		case tools.SecretEnvName(name):
		case slices.ContainsFunc(safePrefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) }) || toolchain[name] ||
			slices.Contains(icebathKept, name) || windows && slices.Contains(windowsEssential, upper):
			env[name] = value
		case strings.HasPrefix(name, "ICEBATH_"):
			dropped = append(dropped, name)
		}
	}
	if len(dropped) > 0 {
		slices.Sort(dropped)
		log.Debug().Int("count", len(dropped)).Str("names", strings.Join(dropped, ", ")).
			Msg("execute_code: dropped non-allowlisted ICEBATH_* variables from the script's environment. Pass one through the profile's " +
				"passthrough variables if a script needs it")
	}
	if key, ok := terminal.PathKey(env); ok {
		env[key] = r.packages.Path(env[key])
	}
	env["ICEBATH_RPC_SOCKET"], env["ICEBATH_RPC_TOKEN"] = socket, token
	if call.Env.Delegated != nil {
		env[tools.DelegatedMarker] = "1"
	}
	env["PYTHONDONTWRITEBYTECODE"], env["PYTHONIOENCODING"], env["PYTHONUTF8"] = "1", "utf-8", "1"
	if zone := timezone(cfg); zone != "" && !windows {
		env["TZ"] = zone
	}
	delete(env, "ICEBATH_TIMEZONE")
	env["PYTHONPATH"] = strings.Join(slices.DeleteFunc([]string{dir, env["PYTHONPATH"]}, func(s string) bool { return s == "" }),
		string(os.PathListSeparator))
	return env
}

// timezone returns the time zone that the profile sets. It returns an empty string when the profile keeps this machine's zone or sets
// an unknown zone name.
func timezone(cfg *config.Config) string {
	zone, err := cfg.Zone()
	if err != nil {
		log.Warn().Err(err).Msg("Ignoring an unknown timezone")
	}
	if zone == nil {
		return ""
	}
	return zone.String()
}

// mode returns the profile's script mode: strict when the setting says strict, and project for every other value.
func mode(cfg *config.Config) string {
	if m := strings.ToLower(strings.TrimSpace(cfg.GetString(codeconfig.Mode))); m == codeconfig.Strict {
		return m
	}
	return codeconfig.Project
}

// python returns the interpreter for the session's scripts. In project mode it is the Python in the active virtualenv or conda
// environment when that Python is usable. Otherwise it is the first usable Python on the session's PATH, then the package manager's
// Python, which the package manager installs when it is missing and the profile allows the install.
func (r *registrant) python(ctx context.Context, cfg *config.Config, env map[string]string) (string, error) {
	if mode(cfg) == codeconfig.Project {
		dir, names := "bin", []string{"python", "python3"}
		if windows {
			dir, names = "Scripts", []string{"python.exe", "python3.exe"}
		}
		for _, variable := range []string{"VIRTUAL_ENV", "CONDA_PREFIX"} {
			root := strings.TrimSpace(env[variable])
			if root == "" {
				continue
			}
			if found := slices.IndexFunc(names, func(name string) bool {
				candidate := filepath.Join(root, dir, name)
				return fsx.Executable(candidate)
			}); found >= 0 {
				candidate := filepath.Join(root, dir, names[found])
				if r.packages.Usable(candidate, env) {
					return candidate, nil
				}
				log.Info().Str("var", variable).Str("python", candidate).
					Msg("execute_code: skipping interpreter (Python version < 3.8 or broken). Using the interpreter on PATH instead.")
				break
			}
		}
	}
	return r.packages.Python(ctx, cfg, env, "execute_code runs Python scripts")
}

// folder returns the working folder for the session's scripts. Strict mode always uses the staging folder. Project mode uses the folder
// where the session's commands last ended, then the session's folder, then the terminal's configured folder, then the staging folder. A
// script never runs in the starting folder for the server process.
func (r *registrant) folder(call *tools.Call, staging string) string {
	cfg := call.Env.Config
	if mode(cfg) != codeconfig.Project {
		return staging
	}
	candidates := []string{r.host.Folder(cfg, call.SessionID), call.Env.Cwd}
	if configured := strings.TrimSpace(cfg.GetString(terminalconfig.Cwd)); configured != "" {
		candidates = append(candidates, fsx.ExpandHome(configured))
	}
	for _, candidate := range candidates {
		if candidate != "" && fsx.IsDir(candidate) {
			return candidate
		}
	}
	return staging
}
