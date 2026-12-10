package terminal

import (
	"maps"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/config/credential"
	monitoringconfig "github.com/nickheyer/icebath/v2/internal/monitoring/config"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// blocked lists the variables that core packages read themselves, which no command gets: the GitHub tokens of internal/git,
// internal/worktrees, internal/packages and internal/update, the token internal/update reads before them, the OpenAI key of
// internal/speech, the terminal's sudo password, the sign-in seed, the key of the HTTP API and the token of /metrics. Every other variable
// no command gets is declared by its owner: a provider, a speech service, a backend, a setting or a registrant of the terminal
var blocked = []string{"GH_TOKEN", "GITHUB_TOKEN", "ICEBATH_GITHUB_TOKEN", "OPENAI_API_KEY", "SUDO_PASSWORD", config.SigninVariable,
	serverconfig.APIKeyVariable, monitoringconfig.TokenVariable}

// forcePrefix marks a variable that a backend sets on purpose, which reaches the command even when the name is a credential
const forcePrefix = "_ICEBATH_FORCE_"

// supervisorIdentity lists the variables that a supervisor or an icebath process gives the one process it started. Child processes never
// get them
var supervisorIdentity = []string{"ICEBATH_LAUNCHD_LABEL", "ICEBATH_GATEWAY_EXTERNAL_SUPERVISOR", "NOTIFY_SOCKET", "WATCHDOG_USEC", "WATCHDOG_PID",
	SpawnEnv}

// LineageEnv marks every process an icebath turn starts, so a single-question run such a process starts is not taken as a person's own
const LineageEnv = "ICEBATH_TURN_LINEAGE"

// lineage lists the variables whose presence marks a process an icebath turn started: the turn's own mark, the mark on the commands of a
// subagent's session and the tag of a background process of the terminal tool
var lineage = []string{LineageEnv, tools.DelegatedMarker, SpawnEnv}

// Launched reports whether the environment that lookup reads, the process's own, carries a mark of lineage. Only presence counts, so an
// empty value counts too. The mark only takes trust away
func Launched(lookup func(string) (string, bool)) bool {
	return slices.ContainsFunc(lineage, func(name string) bool {
		_, ok := lookup(name)
		return ok
	})
}

// internalSecret reports whether the name matches a credential pattern that no fixed list can enumerate
func internalSecret(name string) bool {
	upper := strings.ToUpper(name)
	switch {
	case strings.HasPrefix(upper, "AUXILIARY_") && (strings.HasSuffix(upper, "_API_KEY") || strings.HasSuffix(upper, "_BASE_URL")):
		return true
	case strings.HasPrefix(upper, "GATEWAY_RELAY_") && (strings.HasSuffix(upper, "_SECRET") || strings.HasSuffix(upper, "_KEY") || strings.HasSuffix(upper, "_TOKEN")):
		return true
	// A credential icebath moved out of a settings file into the keys file, which no passthrough list hands to a command
	case strings.HasPrefix(upper, credential.VariablePrefix):
		return true
	}
	return false
}

// secrets has the variables that are managed for the profile, which no command gets and no passthrough list gives, each in capitals: the
// fixed list of those core packages read themselves, the variables of every setting that is Secret or Private, the credentials each
// backend declares, the variables the providers, the speech services and the secret stores read their keys, addresses and headers from,
// and those the registrants of the terminal withhold
type secrets struct {
	names map[string]bool
}

func (t *Terminal) secrets(cfg *config.Config) secrets {
	names := map[string]bool{}
	add := func(variables []string) {
		for _, variable := range variables {
			if variable = strings.TrimSpace(variable); variable != "" {
				names[strings.ToUpper(variable)] = true
			}
		}
	}
	add(blocked)
	for _, section := range cfg.Sections() {
		for _, setting := range section.Settings {
			if setting.Secret || setting.Private {
				add(setting.Env)
			}
		}
	}
	for _, backend := range t.Of(cfg) {
		add(backend.Secrets)
	}
	if t.managing != nil {
		add(t.managing(cfg))
	}
	add(t.Withholds(cfg))
	return secrets{names: names}
}

// Managing sets the function that lists, for a profile, the variables the providers, the speech services and the secret stores read their
// keys, addresses and headers from. These are managed: no command of the profile gets one and no passthrough list gives one. Each command
// start reads the list again
func (t *Terminal) Managing(names func(cfg *config.Config) []string) {
	t.managing = names
}

// has reports whether a command of the profile goes without the variable unless the passthrough list gives it. A managed name, a
// provider's variable among them, is one no passthrough list gives. A name of an internal credential pattern is managed too. A name
// ending in _API_KEY or _AUTH_TOKEN that no owner declares is hidden until the passthrough list gives it
func (s secrets) has(name string) bool {
	upper := strings.ToUpper(name)
	return s.names[upper] || internalSecret(name) || strings.HasSuffix(upper, "_API_KEY") || strings.HasSuffix(upper, "_AUTH_TOKEN")
}

// managed reports whether the variable is icebath's own for the profile, in any case: one its owner declares, one core packages read
// themselves or one of an internal credential pattern. No passthrough list gives such a variable to a command
func (s secrets) managed(name string) bool {
	return s.names[strings.ToUpper(name)] || internalSecret(name)
}

// Passthrough returns the names that the profile lets commands see although they look like credentials. The result never has a
// credential that icebath itself manages
func (t *Terminal) Passthrough(cfg *config.Config) map[string]bool {
	return t.passthrough(cfg, t.secrets(cfg))
}

// passthrough is Passthrough with the profile's credential names already read
func (t *Terminal) passthrough(cfg *config.Config, known secrets) map[string]bool {
	out := map[string]bool{}
	for _, name := range cfg.GetStringSlice(terminalconfig.EnvPassthrough) {
		if name = strings.TrimSpace(name); name == "" {
			continue
		}
		if known.managed(name) {
			log.Warn().Str("name", name).
				Msg("env passthrough: a variable icebath keeps for itself is never passed to commands, so it stays hidden")
			continue
		}
		out[name] = true
	}
	return out
}

// skillValues returns the variable values that skills need, without the credentials that icebath itself manages. A skill must never undo
// the scrub for the keys that icebath manages
func (t *Terminal) skillValues(cfg *config.Config, values map[string]string) map[string]string {
	known := t.secrets(cfg)
	out := map[string]string{}
	for name, value := range values {
		if known.managed(name) {
			log.Warn().Str("name", name).
				Msg("env passthrough: a skill's variable that icebath keeps for itself is refused, so it stays hidden")
			continue
		}
		out[name] = value
	}
	return out
}

// ChildEnv returns the environment for a command that runs on this machine for the profile. It starts from the profile environment,
// the profile .env file and the values from the profile secret stores, layered over this process's environment. It drops the
// credentials that commands must not see, sets HOME by the home mode, points temp files at the profile scratch folder, completes PATH
// and adds extra on top. A name in extra with the _ICEBATH_FORCE_ prefix is set even when it is a credential. It carries LineageEnv
func (t *Terminal) ChildEnv(cfg *config.Config, extra map[string]string) map[string]string {
	return t.childEnv(cfg, cfg.Environ(), extra, nil)
}

// PersonEnv returns ChildEnv for a command a person typed, such as a line run in a window, without any mark of lineage: what it starts
// is the person's own request
func (t *Terminal) PersonEnv(cfg *config.Config, extra map[string]string) map[string]string {
	env := t.childEnv(cfg, cfg.Environ(), extra, nil)
	for _, name := range lineage {
		delete(env, name)
	}
	return env
}

// SessionEnv returns ChildEnv for a session's command that runs on this machine outside a backend shell, such as an interpreter that a
// tool starts. The session client's toolchain replaces the toolchain in the profile environment
func (t *Terminal) SessionEnv(cfg *config.Config, session string) map[string]string {
	return t.childEnv(cfg, t.Client(cfg, session).Toolchain(cfg.Environ()), nil, nil)
}

// childEnv builds ChildEnv from base. Each variable in needed is set and passed through, the same way the profile's passthrough names
// pass
func (t *Terminal) childEnv(cfg *config.Config, base, extra, needed map[string]string) map[string]string {
	known := t.secrets(cfg)
	passed := t.passthrough(cfg, known)
	for name := range needed {
		passed[name] = true
	}
	out := map[string]string{}
	for name, value := range base {
		if !known.has(name) || passed[name] {
			out[name] = value
		}
	}
	// The values that plugins supply for the profile's commands go over the environment, and they never include a credential that
	// icebath itself manages
	for name, value := range t.Supplies(cfg) {
		if value != "" && !known.managed(name) {
			out[name] = value
		}
	}
	for _, layer := range []map[string]string{needed, extra} {
		for name, value := range layer {
			if forced, ok := strings.CutPrefix(name, forcePrefix); ok {
				if !internalSecret(forced) {
					out[forced] = value
				}
				continue
			}
			if !known.has(name) || passed[name] {
				out[name] = value
			}
		}
	}
	for _, name := range supervisorIdentity {
		delete(out, name)
	}
	out[LineageEnv] = "1"
	if key, ok := PathKey(out); ok {
		out[key] = completePath(cfg, out[key])
	}
	dir := cfg.ProfileDir(cfg.Profile())
	if real := RealHome(cfg, out); real != "" {
		out["ICEBATH_REAL_HOME"] = real
	}
	if home := SubprocessHome(cfg, out); home != "" {
		out["HOME"] = home
	}
	scratchTemp(dir, out)
	if runtime.GOOS == "windows" {
		for name, value := range map[string]string{"MSYS_NO_PATHCONV": "1", "MSYS2_ARG_CONV_EXCL": "*"} {
			if _, set := out[name]; !set {
				out[name] = value
			}
		}
	}
	return out
}

// Forwarded returns the values that a remote backend forwards into its sandbox. They come from the profile environment for the
// profile's passthrough names and for the names given, with the values that plugins supply for the profile's commands on top, the same
// way ChildEnv adds them. The result never has a credential that icebath itself manages
func (t *Terminal) Forwarded(cfg *config.Config, names ...string) map[string]string {
	known := t.secrets(cfg)
	return t.forwarded(cfg, known, t.passthrough(cfg, known), t.Supplies(cfg), names)
}

// forwarded is Forwarded with the profile's credential names, passthrough names and plugin values already read
func (t *Terminal) forwarded(cfg *config.Config, known secrets, passed map[string]bool, supplied map[string]string, names []string) map[string]string {
	for name := range passed {
		names = append(names, name)
	}
	out := map[string]string{}
	for _, name := range names {
		if known.managed(name) {
			continue
		}
		if value, ok := cfg.LookupEnv(name); ok {
			out[name] = value
		}
	}
	for name, value := range supplied {
		if value != "" && !known.managed(name) {
			out[name] = value
		}
	}
	out[LineageEnv] = "1"
	return out
}

// machineWide lists the machine variables that every profile shares. A sandbox never unsets them
var machineWide = map[string]bool{"ICEBATH_HOME": true, "ICEBATH_PROFILE": true, "PATH": true, "HOME": true, "USER": true, "LANG": true, "LC_ALL": true,
	"TZ": true, "PWD": true, "SHELL": true, "TMPDIR": true, "VIRTUAL_ENV": true, "PYTHONPATH": true, "SSL_CERT_FILE": true}

// MachineWide reports whether the variable, in any case, is one of the machine variables that every profile shares and every program needs,
// which no owner keeps from commands
func MachineWide(name string) bool {
	return machineWide[strings.ToUpper(name)]
}

// Forward returns the variables that a remote backend gives each command in its sandbox. The values come from this machine for the
// names given and for the profile's passthrough names, with extra on top. The sorted list has the names without a value here, which the
// sandbox unsets, so a value that an earlier command or another profile set there never replaces the missing value. Variables that
// every profile shares, such as PATH, are never unset
func (t *Terminal) Forward(cfg *config.Config, extra map[string]string, names ...string) (map[string]string, []string) {
	known := t.secrets(cfg)
	passed, supplied := t.passthrough(cfg, known), t.Supplies(cfg)
	values := t.forwarded(cfg, known, passed, supplied, slices.Clone(names))
	maps.Copy(values, extra)
	for name := range passed {
		names = append(names, name)
	}
	// A variable that a plugin stopped supplying is unset, the same way a variable that left the profile environment is unset
	for name := range supplied {
		names = append(names, name)
	}
	var unset []string
	for _, name := range names {
		if _, ok := values[name]; ok || !envName.MatchString(name) || machineWide[name] || strings.HasPrefix(name, "TERMINAL_") || slices.Contains(unset, name) {
			continue
		}
		unset = append(unset, name)
	}
	slices.Sort(unset)
	return values, unset
}

// Unset returns the script with a first line that quietly unsets the names
func Unset(script string, names []string) string {
	if len(names) == 0 {
		return script
	}
	return "unset " + strs.Quote(names...) + " 2>/dev/null || true\n" + script
}

// PathKey returns the PATH key in the environment with the spelling that Windows uses there. It returns false when a Windows environment
// has no PATH key
func PathKey(env map[string]string) (string, bool) {
	if runtime.GOOS != "windows" {
		return "PATH", true
	}
	for name := range env {
		if strings.EqualFold(name, "PATH") {
			return name, true
		}
	}
	return "", false
}

// sanePath has the standard PATH entries for an environment that started with a minimal PATH
const sanePath = "/opt/homebrew/bin:/opt/homebrew/sbin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// completePath returns path with the standard folders, the profile bin folder and ~/.local/bin added at the end when missing, and the
// icebath program folder first
func completePath(cfg *config.Config, path string) string {
	if runtime.GOOS != "windows" {
		var entries []string
		add := func(entry string) {
			if entry != "" && !slices.Contains(entries, entry) {
				entries = append(entries, entry)
			}
		}
		for _, entry := range strings.Split(path, ":") {
			add(entry)
		}
		for _, entry := range strings.Split(sanePath, ":") {
			add(entry)
		}
		for _, dir := range []string{filepath.Join(cfg.ProfileDir(cfg.Profile()), "bin"), userLocalBin()} {
			if dir != "" && fsx.IsDir(dir) {
				add(dir)
			}
		}
		path = strings.Join(entries, ":")
	}
	return PrependMissing(path, ownBinDir())
}

// userLocalBin returns ~/.local/bin for the user, or an empty string when the home folder is unknown
func userLocalBin() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "bin")
}

// ownBin caches the last lookup for the icebath program folder, with the search path and the program path that the lookup used
var ownBin struct {
	sync.Mutex
	looked         bool
	path, exe, dir string
}

// ownBinDir returns the folder that has the icebath program, or an empty string when the folder cannot be found. It looks again only
// after the search path or the program path for this process changes
func ownBinDir() string {
	path := os.Getenv("PATH")
	exe, err := os.Executable()
	if err != nil {
		exe = ""
	}
	ownBin.Lock()
	if ownBin.looked && ownBin.path == path && ownBin.exe == exe {
		dir := ownBin.dir
		ownBin.Unlock()
		return dir
	}
	ownBin.Unlock()
	candidate := ""
	if found, err := exec.LookPath("icebath"); err == nil {
		candidate = filepath.Dir(found)
	} else if base := strings.ToLower(filepath.Base(exe)); exe != "" && (base == "icebath" || strings.HasPrefix(base, "icebath.")) {
		candidate = filepath.Dir(exe)
	}
	dir := ""
	if candidate != "" && fsx.IsDir(candidate) {
		dir = candidate
	}
	ownBin.Lock()
	ownBin.looked, ownBin.path, ownBin.exe, ownBin.dir = true, path, exe, dir
	ownBin.Unlock()
	return dir
}

// PrependMissing returns path with the missing folders first. Folders that path already has keep their places
func PrependMissing(path string, dirs ...string) string {
	separator := string(os.PathListSeparator)
	var entries []string
	for _, entry := range strings.Split(path, separator) {
		if entry != "" {
			entries = append(entries, entry)
		}
	}
	var missing []string
	for _, dir := range dirs {
		if dir != "" && !slices.Contains(entries, dir) {
			missing = append(missing, dir)
		}
	}
	if len(missing) == 0 {
		return path
	}
	return strings.Join(append(missing, entries...), separator)
}

// profileHome returns the home folder inside the profile folder when that folder exists, otherwise an empty string
func profileHome(cfg *config.Config) string {
	home := filepath.Join(cfg.ProfileDir(cfg.Profile()), "home")
	if fsx.IsDir(home) {
		return home
	}
	return ""
}

// normHome returns a home path in a form that compares with another home path
func normHome(path string) string {
	if path = strings.TrimSpace(path); path == "" {
		return ""
	}
	if abs, err := filepath.Abs(fsx.ExpandHome(path)); err == nil {
		path = abs
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.ToLower(path)
	}
	return path
}

// RealHome returns the user's own home folder, never the profile home folder
func RealHome(cfg *config.Config, env map[string]string) string {
	get := func(name string) string {
		if value := strings.TrimSpace(env[name]); value != "" {
			return value
		}
		return strings.TrimSpace(os.Getenv(name))
	}
	candidates := []string{get("ICEBATH_REAL_HOME"), get("HOME")}
	if runtime.GOOS != "windows" {
		if u, err := user.Current(); err == nil {
			candidates = append(candidates, strings.TrimSpace(u.HomeDir))
		}
	}
	candidates = append(candidates, get("USERPROFILE"))
	if drive, path := get("HOMEDRIVE"), get("HOMEPATH"); drive != "" && path != "" {
		candidates = append(candidates, drive+path)
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, home)
	}
	profile := normHome(profileHome(cfg))
	for _, candidate := range candidates {
		if key := normHome(candidate); key != "" && key != profile {
			return candidate
		}
	}
	return os.TempDir()
}

// SubprocessHome returns the HOME value that a command gets under the home mode, or an empty string when the command keeps its own HOME
func SubprocessHome(cfg *config.Config, env map[string]string) string {
	profile := profileHome(cfg)
	mode := strings.ToLower(strings.TrimSpace(cfg.GetString(terminalconfig.HomeMode)))
	switch mode {
	case "isolated", "profile_home", "profile-home":
		mode = terminalconfig.HomeProfile
	case "host", "user", "real_home", "real-home":
		mode = terminalconfig.HomeReal
	}
	if mode == terminalconfig.HomeProfile {
		return profile
	}
	real := RealHome(cfg, env)
	current := strings.TrimSpace(env["HOME"])
	repaired := ""
	if normHome(real) != normHome(current) {
		repaired = real
	}
	switch {
	case mode == terminalconfig.HomeReal:
		return repaired
	case profile != "" && InContainer():
		return profile
	case current == "" || normHome(current) == normHome(profile):
		return repaired
	}
	return ""
}

// InContainer reports whether icebath itself runs in a container: a Docker or Podman marker file, a Kubernetes pod, or a container
// runtime in the first process's cgroup or under the root mount. The check runs once because this process never moves while it runs
func InContainer() bool {
	return proc.Contained()
}

// scratchMarker marks the temp variables that icebath, not the user, pointed at the scratch folder
const scratchMarker = "ICEBATH_SCRATCH_DIR"

// tempVars lists the variables that set the temp folder
var tempVars = []string{"TMPDIR", "TMP", "TEMP"}

// scratchTemp points the temp variables at the profile scratch folder unless the user pointed them elsewhere
func scratchTemp(dir string, env map[string]string) {
	ours := env[scratchMarker]
	for _, name := range tempVars {
		if value := strings.TrimSpace(env[name]); value != "" && value != ours {
			return
		}
	}
	scratch := Scratch(dir)
	if scratch == "" {
		return
	}
	for _, name := range tempVars {
		env[name] = scratch
	}
	env[scratchMarker] = scratch
}
