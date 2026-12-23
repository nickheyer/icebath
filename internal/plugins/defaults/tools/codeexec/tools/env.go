package tools

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	codeconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/codeexec/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

const windows = runtime.GOOS == "windows"

var (
	// safePrefixes lists environment variable prefixes inherited by scripts.
	safePrefixes = []string{"PATH", "HOME", "USER", "LANG", "LC_", "TERM", "TMPDIR", "TMP", "TEMP", "SHELL", "LOGNAME", "XDG_", "PYTHONPATH",
		"VIRTUAL_ENV", "CONDA"}
	// icebathKept lists icebath-specific variables preserved in script environments.
	icebathKept = []string{"ICEBATH_HOME", "ICEBATH_PROFILE", "ICEBATH_CONFIG", "ICEBATH_ENV", "ICEBATH_DELEGATED_CHILD_CONTEXT", terminal.LineageEnv}
	// windowsEssential lists standard Windows system variables required by subprocesses.
	windowsEssential = []string{"SYSTEMROOT", "SYSTEMDRIVE", "WINDIR", "COMSPEC", "PATHEXT", "OS", "PROCESSOR_ARCHITECTURE", "NUMBER_OF_PROCESSORS",
		"PUBLIC", "ALLUSERSPROFILE", "PROGRAMDATA", "PROGRAMFILES", "PROGRAMFILES(X86)", "PROGRAMW6432", "APPDATA", "LOCALAPPDATA", "USERPROFILE",
		"USERDOMAIN", "USERNAME", "HOMEDRIVE", "HOMEPATH", "COMPUTERNAME"}
)

// childEnv builds the scrubbed execution environment for local scripts, preserving passthrough, safe, and essential variables.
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
			Msg("execute_code: dropped non-allowlisted ICEBATH_* variables from script environment; add to profile passthrough if needed")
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

// timezone returns the configured IANA timezone name, or "" if unset or invalid.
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

// mode returns the script execution mode (strict or project).
func mode(cfg *config.Config) string {
	if m := strings.ToLower(strings.TrimSpace(cfg.GetString(codeconfig.Mode))); m == codeconfig.Strict {
		return m
	}
	return codeconfig.Project
}

// python resolves the Python interpreter, checking active venv/conda environments in project mode before falling back to managed Python.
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

// folder returns the script working directory, using staging in strict mode and the session directory chain in project mode, and the
// first directory of that chain that no longer exists when the script cannot run where the session expects ("" when it can).
func (r *registrant) folder(call *tools.Call, staging string) (string, string) {
	cfg := call.Env.Config
	if mode(cfg) != codeconfig.Project {
		return staging, ""
	}
	candidates := []string{r.host.Folder(cfg, call.SessionID), call.Env.Cwd}
	if configured := strings.TrimSpace(cfg.GetString(terminalconfig.Cwd)); configured != "" {
		candidates = append(candidates, fsx.ExpandHome(configured))
	}
	missing := ""
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		if fsx.IsDir(candidate) {
			return candidate, missing
		}
		missing = cmp.Or(missing, candidate)
	}
	return staging, missing
}
