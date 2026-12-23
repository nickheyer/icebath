package terminal

import (
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/config/credential"
	monitoringconfig "github.com/lotekrelay/icebath/v2/internal/monitoring/config"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// blocked lists core credential variables excluded from all commands (GitHub tokens, sudo password, sign-in seed, HTTP API key, server
// password and /metrics token). Provider keys and other component secrets are registered by their owners.
var blocked = []string{"GH_TOKEN", "GITHUB_TOKEN", "ICEBATH_GITHUB_TOKEN", "SUDO_PASSWORD", config.SigninVariable,
	serverconfig.APIKeyVariable, serverconfig.TokenVariable, monitoringconfig.TokenVariable}

// forcePrefix marks variables explicitly injected by a backend, bypassing credential filtering.
const forcePrefix = "_ICEBATH_FORCE_"

// PaneToken is the variable through which a terminal pane hands the program it runs the credential of the OSC 7577 program resume
// protocol. The server writes nothing to a terminal, so the credential is of no use to it, and no process it starts inherits it.
const PaneToken = "OSC7577_TOKEN"

// unshared lists the process variables a child process never inherits, even through a passthrough: the notification socket and
// watchdog of systemd, the pane credential, the server password a launch gives, and SpawnEnv, which marks a process the server spawned.
var unshared = []string{"NOTIFY_SOCKET", "WATCHDOG_USEC", "WATCHDOG_PID", PaneToken, serverconfig.TokenVariable, SpawnEnv}

// DropPaneToken removes PaneToken from this process's environment, so nothing the standalone server starts inherits it. Only the
// standalone program calls it, before it starts any process: an embedded server leaves the importing program's environment alone, and
// the environments it builds for what it starts (ChildEnv, PersonEnv, ownEnviron) leave the variable out instead. The server password a
// launch gives leaves the standalone program's environment the same way (config.Config.Take), and the same environments leave it out.
func DropPaneToken() {
	os.Unsetenv(PaneToken)
}

// ownEnviron returns this process's environment without the variables a child never inherits (unshared), for a program the server runs
// for itself.
func ownEnviron() []string {
	return slices.DeleteFunc(os.Environ(), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return slices.ContainsFunc(unshared, func(id string) bool { return strings.EqualFold(id, name) })
	})
}

// LineageEnv marks processes started during an agent turn so nested runs are not treated as direct user invocations.
const LineageEnv = "ICEBATH_TURN_LINEAGE"

// lineage lists variables indicating a process originated from an agent turn, subagent session, or background terminal job.
var lineage = []string{LineageEnv, tools.DelegatedMarker, SpawnEnv}

// internalSecret reports whether name matches a dynamic internal credential naming pattern.
func internalSecret(name string) bool {
	upper := strings.ToUpper(name)
	switch {
	case strings.HasPrefix(upper, "AUXILIARY_") && (strings.HasSuffix(upper, "_API_KEY") || strings.HasSuffix(upper, "_BASE_URL")):
		return true
	case strings.HasPrefix(upper, "GATEWAY_RELAY_") && (strings.HasSuffix(upper, "_SECRET") || strings.HasSuffix(upper, "_KEY") || strings.HasSuffix(upper, "_TOKEN")):
		return true
	// Credentials migrated from settings into the keys file are always withheld.
	case strings.HasPrefix(upper, credential.VariablePrefix):
		return true
	}
	return false
}

// secrets stores uppercase variable names managed for the profile and withheld from commands and passthrough.
type secrets struct {
	names map[string]bool
}

// secrets reads the settings through one snapshot (Reading), so the sections are built once and each layer file, pin file and variable
// is read once for the call instead of once for every setting. The answer is worked out again on every call: the sections come from
// registrants whose state, such as the installed extensions and skills, changes without any signal the settings carry, so a list kept
// between calls could miss a credential added since.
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
	read := cfg.Reading()
	add(credentialNames(read))
	for _, section := range read.Sections() {
		for _, setting := range section.Settings {
			if setting.Secret || setting.Private {
				add(setting.Env)
			}
		}
	}
	for _, backend := range t.all(cfg) {
		add(backend.Secrets)
	}
	if t.managing != nil {
		add(t.managing(cfg))
	}
	add(t.Withholds(cfg))
	return secrets{names: names}
}

// Managing registers a callback returning managed variable names (providers, speech services, secret stores) for the active profile.
func (t *Terminal) Managing(names func(cfg *config.Config) []string) {
	t.managing = names
}

// has reports whether name is blocked unless explicitly allowed by passthrough; managed and internal secret names are never passed through.
func (s secrets) has(name string) bool {
	upper := strings.ToUpper(name)
	return s.names[upper] || internalSecret(name) || strings.HasSuffix(upper, "_API_KEY") || strings.HasSuffix(upper, "_AUTH_TOKEN")
}

// numberedSibling matches the rotation-pool suffix of a key's siblings (<KEY>_2, <KEY>_3).
var numberedSibling = lazyRegexp(`_\d+$`)

// reference matches a ${NAME} or ${env:NAME} reference in a written setting value; wholeReference matches a value that is only one.
var (
	reference      = lazyRegexp(`\$\{(?:env:)?([A-Za-z_][A-Za-z0-9_]*)\}`)
	wholeReference = lazyRegexp(`^\$\{(?:env:)?([A-Za-z_][A-Za-z0-9_]*)\}$`)
)

// pointerField matches a stored field naming the variable a credential is read from (key_env, api_key_env, token_env, secret_env), and
// credentialField one holding a credential value (key, api_key, token, secret, password). Both are matched by shape, so a reader added
// anywhere in the settings is covered without listing it.
var (
	pointerField    = lazyRegexp(`(?:^|_)(?:key|token|secret|password)_env$`)
	credentialField = lazyRegexp(`(?:^|_)(?:key|token|secret|password)$`)
	camelBoundary   = lazyRegexp(`([a-z0-9])([A-Z])`)
)

// credentialNames returns the variables the profile's settings point a credential at, which no fixed list can know: the value of a
// pointer field anywhere in the stored settings (an account reading its key from a variable the operator named), the name a ${NAME}
// pointer resolves to, and every name a credential field or a secret setting references as ${NAME}, whole or embedded. They hold a
// credential icebath uses, so commands never inherit them and the shell snapshot never keeps them.
func credentialNames(cfg *config.Config) []string {
	seen := map[string]bool{}
	var out []string
	named, referenced := envName(), reference()
	add := func(name string) {
		if name = strings.TrimSpace(name); named.MatchString(name) && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	for _, section := range cfg.Sections() {
		if section.Parent == "" {
			credentialsIn(cfg, cfg.Stored(section.Key), add)
		}
		for _, setting := range section.Settings {
			if setting.Secret || setting.Private {
				for _, match := range referenced.FindAllStringSubmatch(Written(cfg, setting.Key), -1) {
					add(match[1])
				}
			}
		}
	}
	return out
}

// credentialsIn walks a stored settings value for pointer and credential fields. The entries of an env block are what its owner hands a
// child process on purpose, so they are not read as credentials.
func credentialsIn(cfg *config.Config, node any, add func(string)) {
	switch value := node.(type) {
	case []any:
		for _, item := range value {
			credentialsIn(cfg, item, add)
		}
	case map[string]any:
		boundary, pointer, whole, valued, referenced := camelBoundary(), pointerField(), wholeReference(), credentialField(), reference()
		for key, item := range value {
			field := strings.ToLower(boundary.ReplaceAllString(key, "${1}_${2}"))
			text, isText := item.(string)
			switch {
			case isText && pointer.MatchString(field):
				if match := whole.FindStringSubmatch(strings.TrimSpace(text)); match != nil {
					text = cfg.Getenv(match[1])
				}
				add(text)
			case isText && valued.MatchString(field):
				for _, match := range referenced.FindAllStringSubmatch(text, -1) {
					add(match[1])
				}
			case field != "env":
				credentialsIn(cfg, item, add)
			}
		}
	}
}

// Consumed returns the subset of names the profile itself consumes as a credential, for variables forwarded implicitly, which no skill,
// operator or server declared: managed and internal secrets, the variables its settings point a credential at (credentialNames), and a
// numbered rotation sibling of any of them (<KEY>_2). It is resolved per call, since settings and managed names differ per profile.
func (t *Terminal) Consumed(cfg *config.Config, names []string) []string {
	known, sibling := t.secrets(cfg), numberedSibling()
	consumed := func(name string) bool {
		return known.managed(name) || known.managed(sibling.ReplaceAllString(strings.ToUpper(name), ""))
	}
	var out []string
	for _, name := range names {
		if consumed(name) {
			out = append(out, name)
		}
	}
	return out
}

// Sourcing registers a callback returning the variables external secret stores supply to a profile, by name.
func (t *Terminal) Sourcing(values func(cfg *config.Config) map[string]string) {
	t.sourcing = values
}

// Sourced returns the variables an external secret store supplies to the profile, minus those the profile consumes as a credential
// (Consumed), for a child meant to read what the user put in that store, such as a stdio MCP server.
func (t *Terminal) Sourced(cfg *config.Config) map[string]string {
	if t.sourcing == nil {
		return nil
	}
	values := t.sourcing(cfg)
	consumed := t.Consumed(cfg, slices.Collect(maps.Keys(values)))
	out := make(map[string]string, len(values))
	for name, value := range values {
		if !slices.Contains(consumed, name) {
			out[name] = value
		}
	}
	return out
}

// managed reports whether name is an icebath-managed credential (case-insensitive) that cannot be exposed via passthrough.
func (s secrets) managed(name string) bool {
	return s.names[strings.ToUpper(name)] || internalSecret(name)
}

// Passthrough returns credential-like variable names allowed for commands by profile config, excluding icebath-managed secrets.
func (t *Terminal) Passthrough(cfg *config.Config) map[string]bool {
	return t.passthrough(cfg, t.secrets(cfg))
}

// passthrough resolves allowed passthrough variable names against known managed secrets.
func (t *Terminal) passthrough(cfg *config.Config, known secrets) map[string]bool {
	out := map[string]bool{}
	for _, name := range cfg.GetStringSlice(terminalconfig.EnvPassthrough) {
		if name = strings.TrimSpace(name); name == "" {
			continue
		}
		if known.managed(name) {
			log.Warn().Str("name", name).
				Msg("env passthrough: icebath-managed variables are never passed to commands, keeping variable hidden")
			continue
		}
		out[name] = true
	}
	return out
}

// skillValues filters skill-requested variables, removing every credential the profile consumes: icebath-managed and internal secrets,
// the variables its settings point a credential at, and the numbered rotation siblings of any of them (the set Consumed reports).
func (t *Terminal) skillValues(cfg *config.Config, values map[string]string) map[string]string {
	known, sibling := t.secrets(cfg), numberedSibling()
	out := map[string]string{}
	for name, value := range values {
		if known.managed(name) || known.managed(sibling.ReplaceAllString(strings.ToUpper(name), "")) {
			log.Warn().Str("name", name).
				Msg("env passthrough: refused icebath-managed skill variable, keeping variable hidden")
			continue
		}
		out[name] = value
	}
	return out
}

// ChildEnv builds the host command environment for the profile by filtering managed secrets, configuring HOME, temp directories,
// and PATH, applying extra (forcing _ICEBATH_FORCE_-prefixed names), and setting LineageEnv.
func (t *Terminal) ChildEnv(cfg *config.Config, extra map[string]string) map[string]string {
	return t.childEnv(cfg, cfg.Environ(), extra, nil)
}

// PersonEnv returns ChildEnv for an interactive user command without lineage markers.
func (t *Terminal) PersonEnv(cfg *config.Config, extra map[string]string) map[string]string {
	env := t.childEnv(cfg, cfg.Environ(), extra, nil)
	for _, name := range lineage {
		delete(env, name)
	}
	return env
}

// SessionEnv returns ChildEnv for a local non-shell session command using the session client's toolchain.
func (t *Terminal) SessionEnv(cfg *config.Config, session string) map[string]string {
	return t.childEnv(cfg, t.Client(cfg, session).Toolchain(cfg.Environ()), nil, nil)
}

// childEnv constructs ChildEnv from base, merging needed variables into both the environment and passthrough set.
func (t *Terminal) childEnv(cfg *config.Config, base, extra, needed map[string]string) map[string]string {
	t.sweepScopes()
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
	// Plugin-supplied values override base while excluding icebath-managed credentials.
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
	for name := range out {
		if slices.ContainsFunc(unshared, func(id string) bool { return strings.EqualFold(id, name) }) {
			delete(out, name)
		}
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

// Forwarded returns profile and plugin-supplied variables to forward into a remote sandbox, excluding icebath-managed credentials.
func (t *Terminal) Forwarded(cfg *config.Config, names ...string) map[string]string {
	known := t.secrets(cfg)
	return t.forwarded(cfg, known, t.passthrough(cfg, known), t.Supplies(cfg), names)
}

// forwarded collects forwarded variables using precomputed secrets, passthroughs, and plugin values.
func (t *Terminal) forwarded(cfg *config.Config, known secrets, passed map[string]bool, supplied map[string]string, names []string) map[string]string {
	for name := range passed {
		names = append(names, name)
	}
	out := map[string]string{}
	for _, name := range names {
		if known.managed(name) || slices.ContainsFunc(unshared, func(id string) bool { return strings.EqualFold(id, name) }) {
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

// machineWide reports whether name, matched exactly, is a shared machine variable that sandboxes never unset.
func machineWide(name string) bool {
	switch name {
	case "ICEBATH_HOME", "ICEBATH_PROFILE", "PATH", "HOME", "USER", "LANG", "LC_ALL", "TZ", "PWD", "SHELL", "TMPDIR", "VIRTUAL_ENV",
		"PYTHONPATH", "SSL_CERT_FILE":
		return true
	}
	return false
}

// MachineWide reports whether name (case-insensitive) is a shared machine variable never withheld from commands.
func MachineWide(name string) bool {
	return machineWide(strings.ToUpper(name))
}

// Forward returns variables to set in a remote sandbox and a sorted list of missing names to unset (excluding machine-wide variables such as PATH).
func (t *Terminal) Forward(cfg *config.Config, extra map[string]string, names ...string) (map[string]string, []string) {
	known := t.secrets(cfg)
	passed, supplied := t.passthrough(cfg, known), t.Supplies(cfg)
	values := t.forwarded(cfg, known, passed, supplied, slices.Clone(names))
	maps.Copy(values, extra)
	for name := range passed {
		names = append(names, name)
	}
	// Unset variables that a plugin no longer supplies or that were removed from the profile environment.
	for name := range supplied {
		names = append(names, name)
	}
	var unset []string
	named := envName()
	for _, name := range names {
		if _, ok := values[name]; ok || !named.MatchString(name) || machineWide(name) || strings.HasPrefix(name, "TERMINAL_") ||
			slices.Contains(unset, name) {
			continue
		}
		unset = append(unset, name)
	}
	slices.Sort(unset)
	return values, unset
}

// Unset prepends a shell command to script that silently unsets names.
func Unset(script string, names []string) string {
	if len(names) == 0 {
		return script
	}
	return "unset " + strs.Quote(names...) + " 2>/dev/null || true\n" + script
}

// PathKey returns the case-preserved PATH key in env, or false on Windows if PATH is absent.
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

// sanePath provides fallback PATH entries for minimal environments.
const sanePath = "/opt/homebrew/bin:/opt/homebrew/sbin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// completePath appends standard directories, the profile bin folder and ~/.local/bin to path when they are missing. The folder of the
// icebath program is never put on it for a child's sake: no command the agent runs has a use for the icebath program.
func completePath(cfg *config.Config, path string) string {
	if runtime.GOOS == "windows" {
		return path
	}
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
	return strings.Join(entries, ":")
}

// userLocalBin returns the user's ~/.local/bin path, or empty if the home directory is unavailable.
func userLocalBin() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "bin")
}

// PrependMissing prepends any dirs not already present in path while preserving existing order.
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

// profileHome returns the profile's home subdirectory if it exists, or empty otherwise.
func profileHome(cfg *config.Config) string {
	home := filepath.Join(cfg.ProfileDir(cfg.Profile()), "home")
	if fsx.IsDir(home) {
		return home
	}
	return ""
}

// normHome normalizes a home path for cross-platform comparison.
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

// RealHome returns the user's actual home directory, never the profile home directory.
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

// SubprocessHome returns the HOME override for the configured home mode, or empty to preserve the existing HOME.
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

// InContainer reports whether icebath is running inside a container (cached for the process lifetime).
func InContainer() bool {
	return proc.Contained()
}

// scratchMarker tracks temp variables managed by icebath rather than set by the user.
const scratchMarker = "ICEBATH_SCRATCH_DIR"

// tempVars lists standard temporary directory environment variables.
var tempVars = []string{"TMPDIR", "TMP", "TEMP"}

// scratchTemp sets tempVars to the profile scratch directory unless overridden by the user.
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
