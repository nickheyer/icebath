package config

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config/credential"
	"github.com/lotekrelay/icebath/v2/internal/config/remote"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Environment provides profile environment variables beyond .env and the process environment (such as secret stores).
type Environment interface {
	// Lookup returns the variable value for the config's profile and whether it is set.
	Lookup(c *Config, name string) (string, bool)
	// Environ returns all variables available to the profile.
	Environ(c *Config) map[string]string
	// Origin returns the human-readable source name for a variable, or "" for .env or the process environment.
	Origin(c *Config, name string) string
}

// envName matches valid environment variable identifiers.
var envName = lazyRegexp(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Process environment variables propagated to child processes for a profile.
const (
	HomeVariable    = "ICEBATH_HOME"
	ProfileVariable = "ICEBATH_PROFILE"
	// ServerProfileVariable names the profile a client program uses on a remote server, carried to the programs it starts.
	ServerProfileVariable = "ICEBATH_SERVER_PROFILE"
	// EnvironVariable identifies the profile that started this process so served profiles do not inherit its secrets.
	EnvironVariable = "ICEBATH_ENVIRON_PROFILE"
)

// Carried returns the propagation environment variables for the active profile, or an empty map if none.
func (c *Config) Carried() map[string]string {
	profile := c.Profile()
	if profile == "" {
		return map[string]string{}
	}
	return map[string]string{
		HomeVariable:    c.Dir(),
		ProfileVariable: profile,
		EnvironVariable: profile,
	}
}

// EnvName reports whether name is a valid environment variable identifier.
func EnvName(name string) bool {
	return envName().MatchString(name)
}

// unwritable lists environment variables that .env writes reject for security and process isolation.
var unwritable = sync.OnceValue(func() map[string]bool {
	return map[string]bool{
		"LD_PRELOAD": true, "LD_LIBRARY_PATH": true, "LD_AUDIT": true, "LD_DEBUG": true, "DYLD_INSERT_LIBRARIES": true, "DYLD_LIBRARY_PATH": true,
		"DYLD_FRAMEWORK_PATH": true, "DYLD_FALLBACK_LIBRARY_PATH": true, "DYLD_FALLBACK_FRAMEWORK_PATH": true, "PYTHONPATH": true, "PYTHONHOME": true,
		"PYTHONSTARTUP": true, "PYTHONUSERBASE": true, "PYTHONEXECUTABLE": true, "PYTHONNOUSERSITE": true, "PYTHONBREAKPOINT": true,
		"PYTHONCASEOK": true, "NODE_OPTIONS": true, "NODE_PATH": true, "PERL5OPT": true, "PERL5LIB": true, "PERLLIB": true, "RUBYOPT": true,
		"RUBYLIB": true, "CLASSPATH": true, "JAVA_TOOL_OPTIONS": true, "_JAVA_OPTIONS": true, "JDK_JAVA_OPTIONS": true, "GOFLAGS": true,
		"RUSTFLAGS": true, "PATH": true, "SHELL": true, "BROWSER": true, "EDITOR": true, "VISUAL": true, "PAGER": true, "MANPAGER": true,
		"GIT_SSH_COMMAND": true, "GIT_EXEC_PATH": true, "GIT_SHELL": true, "GIT_SSH": true, "GIT_ASKPASS": true, "SSH_ASKPASS": true,
		"SUDO_ASKPASS": true, "GIT_EDITOR": true, "GIT_SEQUENCE_EDITOR": true, "GIT_PAGER": true, "GIT_EXTERNAL_DIFF": true, "GIT_PROXY_COMMAND": true,
		"GIT_TEMPLATE_DIR": true, "GIT_DIR": true, "BASH_ENV": true, "ENV": true, "ZDOTDIR": true, "PROMPT_COMMAND": true, "VIMINIT": true,
		"EXINIT": true, HomeVariable: true, ProfileVariable: true, ServerProfileVariable: true, "ICEBATH_CONFIG": true, "ICEBATH_ENV": true,
		"ICEBATH_CONFIG_PATH": true, "ICEBATH_ENV_PATH": true, "ICEBATH_OPTIONAL_MCPS": true, "ICEBATH_YOLO_MODE": true, "ICEBATH_ACCEPT_HOOKS": true,
		"ICEBATH_REDACT_SECRETS": true, "ICEBATH_INTERACTIVE": true, "ICEBATH_EXEC_ASK": true, "ICEBATH_GATEWAY_SESSION": true,
		"ICEBATH_CRON_SESSION": true, "ICEBATH_SINGLE_QUERY_SESSION": true, "ICEBATH_SESSION_KEY": true, "ICEBATH_SESSION_PLATFORM": true,
		"ICEBATH_RUNTIME_DIR": true, "ICEBATH_LAZY_INSTALLS": true, EnvironVariable: true, ManagedDirEnv: true, ManagedSystemEnv: true,
		BackendEnv: true, remote.URLEnv: true, remote.InstanceEnv: true, ServerTokenVariable: true,
	}
})

// ServerTokenVariable gives an icebath server its password in place of the saved one. It is a launch variable (LaunchOnly): the settings
// read it only where Deployment reads, a keys file never holds it, a secret store never supplies it, and Environ leaves it out of every
// child environment. While it is set, the setting that names it is locked (ByLaunch).
const ServerTokenVariable = "ICEBATH_SERVER_TOKEN"

// launchOnly reports whether the upper-case name is a variable restricted to process launch or deployment, never read from .env or
// secret stores.
func launchOnly(upper string) bool {
	switch upper {
	case HomeVariable, ProfileVariable, EnvironVariable, ManagedDirEnv, ManagedSystemEnv, BackendEnv, remote.URLEnv, remote.InstanceEnv,
		ServerTokenVariable:
		return true
	}
	return false
}

// LaunchOnly reports whether name is a launch-only or deployment-only environment variable.
func LaunchOnly(name string) bool {
	return launchOnly(strings.ToUpper(name))
}

func fold(name string) string {
	if runtime.GOOS == "windows" {
		return strings.ToUpper(name)
	}
	return name
}

// unwritablePrefixes lists variable name prefixes rejected by .env writes.
var unwritablePrefixes = []string{"LD_", "DYLD_", "GIT_CONFIG_"}

// controlled reports whether the already folded name is a loader, interpreter, command, or icebath variable that .env writes refuse.
func controlled(folded string) bool {
	return unwritable()[folded] || slices.ContainsFunc(unwritablePrefixes, func(prefix string) bool { return strings.HasPrefix(folded, prefix) })
}

// Controls reports whether name is a variable that controls program startup, file locations, or security policy (the names .env writes
// refuse): launch-only variables, loader and interpreter hooks, and command or editor overrides. It ignores case, because the variable
// may reach commands on another system, such as a container or a remote machine, whose case rules differ from this one.
func Controls(name string) bool {
	upper := strings.ToUpper(name)
	return launchOnly(upper) || controlled(upper)
}

// Controls reports whether name is a variable Controls refuses or one a plugin declares as deciding how processes launch, ignoring case.
func (c *Config) Controls(name string) bool {
	return Controls(name) || c.launches(strings.ToUpper(name), strings.ToUpper)
}

// launches reports whether a variable name a plugin declares as deciding how processes launch matches folded once folded the same way.
func (c *Config) launches(folded string, foldName func(string) string) bool {
	c.mu.RLock()
	launching := c.launching
	c.mu.RUnlock()
	return launching != nil && slices.ContainsFunc(launching(), func(launch string) bool { return foldName(launch) == folded })
}

// credentialEndings lists variable suffixes treated as credentials.
var credentialEndings = []string{"_API_KEY", "_TOKEN", "_SECRET", "_KEY", "_PASSWORD", "_PASSWD"}

// Credential reports whether name ends with a known credential suffix.
func Credential(name string) bool {
	return slices.ContainsFunc(credentialEndings, func(ending string) bool { return strings.HasSuffix(name, ending) })
}

// UseEnvironment configures the Environment provider used for all profiles.
func (c *Config) UseEnvironment(environment Environment) {
	defer c.readAgain()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.environment = environment
}

func (c *Config) layer() Environment {
	if c.plain {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.environment
}

// Plain returns a Config that reads variables only from .env and the process environment, skipping Environment providers.
func (c *Config) Plain() *Config {
	return &Config{core: c.core, profile: c.profile, plain: true, making: c.making, batch: c.batch}
}

// LookupEnv resolves a variable for the profile across managed .env, Environment providers, profile .env, layers, and process env.
// The layers it passes, which read the away markers and the profile .env more than once, are read once for the call (calling).
func (c *Config) LookupEnv(name string) (string, bool) {
	c = c.calling()
	found := keep(c.standing(), topic{kind: "variable", name: name}, func() lookedUp {
		value, ok := c.lookupEnv(name)
		return lookedUp{value: value, ok: ok}
	})
	return found.value, found.ok
}

// lookedUp caches a LookupEnv result.
type lookedUp struct {
	value string
	ok    bool
}

// lookupEnv resolves name without reading-cache memoization.
func (c *Config) lookupEnv(name string) (string, bool) {
	// Launch-only variables come strictly from launch/deployment context.
	if LaunchOnly(name) {
		switch strings.ToUpper(name) {
		case HomeVariable, ProfileVariable, EnvironVariable:
			if value, ok := c.Carried()[fold(name)]; ok {
				return value, true
			}
			return os.LookupEnv(name)
		case ManagedDirEnv, ManagedSystemEnv:
			return os.LookupEnv(name)
		}
		// Every other launch variable (the settings backend, the remote settings, the server password) is a deployment variable: it never
		// comes from a profile's keys file, a layer or a secret store.
		value := c.Deployment(fold(name))
		return value, value != ""
	}
	if value, ok := c.loadedAdminEnv()[name]; ok {
		return value, true
	}
	if environment := c.layer(); environment != nil {
		return environment.Lookup(c, name)
	}
	if value, ok := c.Loaded()[name]; ok {
		return value, true
	}
	over, fill := c.Layers()
	if value, ok := over[name]; ok {
		return value, true
	}
	if value, ok := c.LookupProcess(name); ok {
		return value, true
	}
	value, ok := fill[name]
	return value, ok
}

// Shared reports whether name is shared across all profiles (machine, XDG, proxy, launch-only, or global setting env vars).
func (c *Config) Shared(name string) bool {
	if proc.Machined(name) {
		return true
	}
	folded := fold(name)
	if strings.HasPrefix(folded, "XDG_") {
		return true
	}
	switch folded {
	case "SSL_CERT_FILE", "SSL_CERT_DIR", ServerProfileVariable:
		return true
	}
	switch strings.ToUpper(name) {
	case "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY":
		return true
	}
	if LaunchOnly(name) {
		return true
	}
	for _, registrant := range c.snapshot().registrants {
		fixed, ok := registrant.(Sections)
		if !ok {
			continue
		}
		for _, section := range fixed {
			if !c.Global(section.Key) {
				continue
			}
			for _, setting := range section.Settings {
				for _, env := range setting.Env {
					if fold(env) == folded {
						return true
					}
				}
			}
		}
	}
	return false
}

// foreignEnviron reports whether this process was launched with another profile's environment in the same config directory.
func (c *Config) foreignEnviron() bool {
	marker := os.Getenv(EnvironVariable)
	if marker == "" || marker == c.Profile() {
		return false
	}
	home := os.Getenv(HomeVariable)
	if home == "" {
		return false
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(filepath.Clean(home), filepath.Clean(c.Dir()))
	}
	return filepath.Clean(home) == filepath.Clean(c.Dir())
}

// LookupProcess returns the process environment value for name, the variables Take moved out included, hiding non-shared variables from
// foreign profile launches.
func (c *Config) LookupProcess(name string) (string, bool) {
	if c.foreignEnviron() && !c.Shared(name) {
		return "", false
	}
	if value, ok := c.launched(name); ok {
		return value, true
	}
	return os.LookupEnv(name)
}

// Take moves the named variables out of this process's environment, which every process it starts would otherwise inherit, and keeps
// their values for these settings and every Config made from them: Deployment, SharedEnv, LookupProcess and Computer read the values
// the variables had, while Environ and ProcessEnv leave them out. Only a program that owns its process calls it, before it starts any
// process. An embedded server leaves its program's environment alone.
func (c *Config) Take(names ...string) {
	c.envMu.Lock()
	defer c.envMu.Unlock()
	kept := map[string]string{}
	if held := c.launchEnv.Load(); held != nil {
		maps.Copy(kept, *held)
	}
	for _, name := range names {
		if value, ok := os.LookupEnv(name); ok {
			kept[fold(name)] = value
			os.Unsetenv(name)
		}
	}
	c.launchEnv.Store(&kept)
}

// launched returns the value Take moved out of this process's environment for name. It takes no lock, because loadLayers reads the
// process environment while it holds envMu.
func (c *core) launched(name string) (string, bool) {
	held := c.launchEnv.Load()
	if held == nil {
		return "", false
	}
	value, ok := (*held)[fold(name)]
	return value, ok
}

// ProcessEnv returns the process environment visible to this profile, filtering out non-shared variables from foreign profile launches.
func (c *Config) ProcessEnv() map[string]string {
	out := Process()
	if !c.foreignEnviron() {
		return out
	}
	for name := range out {
		if !c.Shared(name) {
			delete(out, name)
		}
	}
	return out
}

// Getenv returns the profile's value for name, or "" if unset.
func (c *Config) Getenv(name string) string {
	value, _ := c.LookupEnv(name)
	return value
}

// EnvOf returns name for profile if that profile exists locally, falling back to the host computer value.
func (c *Config) EnvOf(profile, name string) string {
	if profile != "" && c.Exists(profile) {
		return c.In(profile).Getenv(name)
	}
	return c.Computer(name)
}

// Computer returns the host-level value for name from managed .env or the process environment, the variables Take moved out included.
func (c *Config) Computer(name string) string {
	if value, ok := c.loadedAdminEnv()[name]; ok {
		return value
	}
	if value, ok := c.launched(name); ok {
		return value
	}
	return os.Getenv(name)
}

// Variable returns the effective setting value mapped to env var name, falling back to Getenv(name).
func (c *Config) Variable(name string) string {
	for _, section := range c.Sections() {
		for _, setting := range section.Settings {
			if slices.Contains(setting.Env, name) {
				return c.GetString(setting.Key)
			}
		}
	}
	return c.Getenv(name)
}

// Environ returns the merged environment map for the profile in precedence order. The layers and the .env beside the program, read
// once for each deployment variable, are read once for the call (calling).
func (c *Config) Environ() map[string]string {
	c = c.calling()
	var out map[string]string
	if environment := c.layer(); environment != nil {
		out = environment.Environ(c)
	} else {
		over, fill := c.Layers()
		out = maps.Clone(fill)
		maps.Copy(out, c.ProcessEnv())
		maps.Copy(out, over)
		maps.Copy(out, c.Loaded())
	}
	if out == nil {
		out = map[string]string{}
	}
	maps.Copy(out, c.loadedAdminEnv())
	// Launch-only variables come strictly from launch/deployment context.
	maps.DeleteFunc(out, func(name, _ string) bool { return LaunchOnly(name) })
	for _, name := range []string{ManagedDirEnv, ManagedSystemEnv} {
		if value, ok := os.LookupEnv(name); ok {
			out[name] = value
		}
	}
	for _, name := range append([]string{BackendEnv}, remote.DeploymentEnv...) {
		if value := c.Deployment(name); value != "" {
			out[name] = value
		}
	}
	if carried := c.Carried(); len(carried) > 0 {
		maps.Copy(out, carried)
	} else {
		for _, name := range []string{HomeVariable, ProfileVariable, EnvironVariable} {
			if value, ok := os.LookupEnv(name); ok {
				out[name] = value
			}
		}
	}
	return out
}

// EnvOrigin returns the source label for name (declarer, administrator, or secret store), or "" for .env or process env.
func (c *Config) EnvOrigin(name string) string {
	if _, ok := c.loadedAdminEnv()[name]; ok {
		return strs.Lower(c.Pinner())
	}
	if environment := c.layer(); environment != nil {
		return environment.Origin(c, name)
	}
	return ""
}

// opToken overrides reading .op.env when already set in the shell or profile .env.
const opToken = "OP_SERVICE_ACCOUNT_TOKEN"

// opFile is the fallback environment file in a profile directory for service account tokens.
const opFile = ".op.env"

// ProjectEnvPath returns the .env path alongside the icebath executable, or "" if unavailable. The path names the folder of the program
// this process runs and is resolved once for the process, so the program layer, the deployment variables and the follow watcher all
// read and watch the same file, and a lookup costs no walk of the program's path.
func ProjectEnvPath() string {
	return projectEnv()
}

// projectEnv resolves ProjectEnvPath on its first call.
var projectEnv = sync.OnceValue(func() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return filepath.Join(filepath.Dir(fsx.Resolved(exe)), ".env")
})

// Layers returns the override (over) and fallback (fill) environment maps from .op.env and the program .env.
func (c *Config) Layers() (over, fill map[string]string) {
	read := keep(c.standing(), topic{kind: "layers"}, c.loadLayers)
	return read.over, read.fill
}

// loadLayers reloads .op.env and the program .env when their file versions change.
func (c *Config) loadLayers() envLayers {
	name := c.Profile()
	path := c.EnvPath()
	// A profile a plugin runs elsewhere has no layer of its own on this host: its .op.env is not read, and the .env beside icebath
	// applies as it does for a profile without a .env.
	if c.Away() != nil {
		path = ""
	}
	op, project := "", ProjectEnvPath()
	if path != "" {
		op = filepath.Join(filepath.Dir(path), opFile)
	}
	stamp, settled := versions(path, op, project)
	c.envMu.Lock()
	defer c.envMu.Unlock()
	if read, ok := c.layers[name]; ok && read.settled && read.stamp == stamp {
		return read
	}
	read, err := ReadDotenv(project)
	if err != nil && c.once("dotenv", project, version(project)) {
		log.Warn().Str("path", project).Err(err).Msg("Failed to read .env beside icebath, skipping its variables")
	}
	c.tellMalformed(project, version(project))
	over, fill := map[string]string{}, map[string]string{}
	if path != "" {
		dotenv, _ := ReadDotenv(path)
		if tok, _ := c.LookupProcess(opToken); tok == "" && dotenv[opToken] == "" {
			vars, err := ReadDotenv(op)
			if err != nil && c.once("dotenv", op, version(op)) {
				log.Warn().Err(err).Msg("Failed to read profile .op.env, skipping its variables")
			}
			c.tellMalformed(op, version(op))
			maps.Copy(fill, vars)
		}
	}
	if path != "" && fsx.Exists(path) {
		for key, value := range read {
			if _, ok := fill[key]; !ok {
				fill[key] = value
			}
		}
	} else {
		over = read
	}
	// Notify freshness listeners before releasing the lock if layer variables changed.
	if was := c.layers[name]; !maps.Equal(was.over, over) || !maps.Equal(was.fill, fill) {
		defer c.core.freshened(name)
	}
	c.layers[name] = envLayers{over: over, fill: fill, stamp: stamp, settled: settled}
	return c.layers[name]
}

// envLayers caches parsed layer maps and file stamps for a profile.
type envLayers struct {
	over, fill map[string]string
	stamp      string
	settled    bool
}

// Process returns this process's environment as a map, keeping the first occurrence of duplicate keys.
func Process() map[string]string {
	out := map[string]string{}
	for _, entry := range os.Environ() {
		if name, value, ok := strings.Cut(entry, "="); ok && name != "" {
			if _, seen := out[name]; !seen {
				out[name] = value
			}
		}
	}
	return out
}

// EnvPath returns the path to the profile's .env file, or "" if no profile is active.
func (c *Config) EnvPath() string {
	name := c.Profile()
	if name == "" {
		return ""
	}
	return filepath.Join(c.ProfileDir(name), ".env")
}

// envFile caches parsed .env values and file stamp.
type envFile struct {
	stamp   string
	settled bool
	values  map[string]string
}

// Dotenv returns the parsed variables from the profile's .env file.
func (c *Config) Dotenv() map[string]string {
	path := c.EnvPath()
	if path == "" {
		return nil
	}
	return keep(c.standing(), topic{kind: "dotenv", name: path}, func() map[string]string { return c.loadDotenv(path) })
}

// loadDotenv reads and caches the .env file at path when its file version changes.
func (c *Config) loadDotenv(path string) map[string]string {
	stamp, settled := fsx.Settled(path)
	c.envMu.Lock()
	defer c.envMu.Unlock()
	if read, ok := c.dotenvs[path]; ok && read.settled && read.stamp == stamp {
		return read.values
	}
	read, err := ReadDotenv(path)
	if err != nil && c.once("dotenv", path, stamp) {
		log.Warn().Str("path", path).Err(err).Msg("Failed to read profile .env, skipping its variables")
	}
	c.tellMalformed(path, stamp)
	// Notify freshness listeners before releasing the lock if .env variables changed.
	if was := c.dotenvs[path]; !maps.Equal(was.values, read) {
		defer c.core.freshened(c.core.profileOfFile(path))
	}
	c.dotenvs[path] = envFile{stamp: stamp, settled: settled, values: read}
	return read
}

// tellMalformed logs a one-time warning for malformed lines in the .env file at path.
func (c *Config) tellMalformed(path, stamp string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	lines := Malformed(data)
	if len(lines) == 0 || !c.once("dotenv-malformed", path, stamp) {
		return
	}
	if len(lines) == 1 {
		log.Warn().Str("path", path).Msgf("Line %d in %s is not a valid NAME=value assignment and sets nothing. Close all quotes and allow "+
			"only comments after closing quotes.", lines[0], path)
		return
	}
	numbers := make([]string, len(lines))
	for i, line := range lines {
		numbers[i] = strconv.Itoa(line)
	}
	log.Warn().Str("path", path).Msgf("Lines %s in %s are not valid NAME=value assignments and set nothing. Close all quotes and allow "+
		"only comments after closing quotes.", strings.Join(numbers, ", "), path)
}

// pinnedBackend allows a profile with an unreadable .env to start when managed policy pins terminal.backend.
const pinnedBackend = "terminal.backend"

// readableEnv verifies the profile's .env can be read, unless terminal.backend is pinned by managed policy.
func (c *Config) readableEnv() error {
	path := c.EnvPath()
	if path == "" {
		return nil
	}
	_, err := ReadDotenv(path)
	if err == nil {
		return nil
	}
	pin, _ := c.pinnedAt(registered(pinnedBackend))
	if backend, _ := pin.(string); !errors.Is(err, fs.ErrPermission) || strings.TrimSpace(backend) == "" {
		return fmt.Errorf("Cannot read keys file %s: %v. %s", path, err, readFix(err))
	}
	// Log once per file version.
	if c.once("dotenv", path, version(path)) {
		log.Warn().Msgf("Cannot read %s. Managed scope pins terminal.backend, so it loads as absent", path)
	}
	return nil
}

// forgetDotenv clears cached .env and layer state for profile name, or all profiles when name is empty.
func (c *core) forgetDotenv(name string) {
	c.envMu.Lock()
	defer c.envMu.Unlock()
	if name == "" {
		clear(c.dotenvs)
		clear(c.layers)
		c.adminEnv = nil
		return
	}
	delete(c.dotenvs, filepath.Join(c.dir, profiles, name, ".env"))
	delete(c.layers, name)
}

// Launching registers a callback returning variable names that control process launching and are blocked from .env writes.
func (c *Config) Launching(names func() []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.launching = names
}

// envWritable validates whether name can be safely written to the .env file at path.
func (c *Config) envWritable(name, path string) error {
	if !EnvName(name) {
		return fmt.Errorf("%q is not a valid variable name. Use letters, digits, and underscores, without starting with a digit.", name)
	}
	folded := fold(name)
	if LaunchOnly(name) {
		// A keys file never sets a launch variable, so a value written there would do nothing.
		return fmt.Errorf("icebath reads %s only where it starts, from its environment or its deployment files, never from a keys file, "+
			"so it was not saved. Set it where icebath starts.", strings.ToUpper(name))
	}
	if c.launches(folded, fold) || controlled(folded) {
		return fmt.Errorf("icebath refuses to save %s because it controls program startup, file locations, or security policy. Edit %s "+
			"manually to set it anyway.", name, filepath.Clean(path))
	}
	return nil
}

// declaresSecret reports whether any registered setting with Secret set specifies the variable in its Env.
func (c *Config) declaresSecret(name string) bool {
	target := fold(name)
	for _, section := range c.Sections() {
		for _, setting := range section.Settings {
			if setting.Secret && slices.ContainsFunc(setting.Env, func(env string) bool { return fold(env) == target }) {
				return true
			}
			if setting.Entry != nil {
				for _, field := range setting.Entry.Fields {
					if field.Secret && slices.ContainsFunc(field.Env, func(env string) bool { return fold(env) == target }) {
						return true
					}
				}
			}
		}
	}
	return false
}

// dotenvValue returns the variable's value from the profile's .env, matching case on Windows.
func (c *Config) dotenvValue(name string) string {
	dotenv := c.Dotenv()
	if value, ok := dotenv[name]; ok {
		return value
	}
	if runtime.GOOS == "windows" {
		target := fold(name)
		for k, value := range dotenv {
			if fold(k) == target {
				return value
			}
		}
	}
	return ""
}

// envRefusal converts a LockedError into a plain error for .env write refusals.
func envRefusal(locked *LockedError) error {
	return errors.New(locked.Refusal())
}

// SaveEnv writes or updates name in the profile's .env file with 0600 permissions, rejecting masked values and cleaning invalid characters.
func (c *Config) SaveEnv(name, value string) error {
	c.readAgain()
	defer c.readAgain()
	path := c.EnvPath()
	if path == "" {
		return errors.New("Cannot determine which .env file to save because no profile is active.")
	}
	if c.Ignored() {
		return &IgnoredError{}
	}
	if locked := c.envLock(name); locked != nil {
		return envRefusal(locked)
	}
	if err := c.envWritable(name, path); err != nil {
		return err
	}
	if profile := c.Profile(); profile != "" && profile != defaultProfile && !fsx.IsDir(filepath.Dir(path)) {
		return &GoneError{Profile: profile}
	}
	secret := c.declaresSecret(name)
	if err := credential.EnvRefusal(name, value, secret, c.dotenvValue(name), c.Getenv(name)); err != nil {
		return err
	}
	value, warning := credential.EnvValue(name, value, secret)
	if warning != "" {
		log.Warn().Msg(strings.TrimSpace(warning))
	}
	return c.writeEnv(path, name, value)
}

// RestoreEnv reverts name in the profile's .env file to its prior state after a failed multi-file operation.
func (c *Config) RestoreEnv(name, value string, had bool) error {
	if !had {
		_, err := c.RemoveEnv(name)
		return err
	}
	c.readAgain()
	defer c.readAgain()
	path := c.EnvPath()
	if path == "" {
		return errors.New("Cannot determine which .env file to save because no profile is active.")
	}
	if c.Ignored() {
		return &IgnoredError{}
	}
	if locked := c.envLock(name); locked != nil {
		return envRefusal(locked)
	}
	if !EnvName(name) {
		return fmt.Errorf("%q is not a valid variable name. Use letters, digits, and underscores, without starting with a digit.", name)
	}
	if profile := c.Profile(); profile != "" && profile != defaultProfile && !fsx.IsDir(filepath.Dir(path)) {
		return &GoneError{Profile: profile}
	}
	return c.writeEnv(path, name, value)
}

// writeEnv updates or appends name=value in the .env file at path under lock.
func (c *Config) writeEnv(path, name, value string) error {
	err := fsx.UpdateKeep(path, 0o600, c.othersKept(), func(data []byte) ([]byte, error) {
		data = Recoded(data)
		line := name + "=" + quote(value)
		var out []byte
		from, done := 0, false
		for _, one := range Assignments(data) {
			if fold(one.Name) != fold(name) {
				continue
			}
			out = append(out, data[from:one.Start]...)
			if done {
				from = one.After(data)
				continue
			}
			out, from, done = append(out, line...), one.End, true
		}
		out = append(out, data[from:]...)
		if !done {
			// Append immediately after a bare UTF-8 BOM without inserting an extra newline.
			if n := len(out); n > 0 && string(out) != utf8Mark && out[n-1] != '\n' && out[n-1] != '\r' {
				out = append(out, '\n')
			}
			out = append(out, line+"\n"...)
		}
		return out, nil
	})
	c.forgetDotenv(c.Profile())
	return err
}

// RemoveEnv deletes all assignments of name from the profile's .env file and reports whether any were removed.
func (c *Config) RemoveEnv(name string) (bool, error) {
	c.readAgain()
	defer c.readAgain()
	if c.Ignored() {
		return false, &IgnoredError{}
	}
	if locked := c.envLock(name); locked != nil {
		return false, envRefusal(locked)
	}
	if !EnvName(name) {
		return false, fmt.Errorf("%q is not a valid variable name. Use letters, digits, and underscores, without starting with a digit.", name)
	}
	path := c.EnvPath()
	if path == "" {
		return false, nil
	}
	if profile := c.Profile(); profile != "" && profile != defaultProfile && !fsx.IsDir(filepath.Dir(path)) {
		return false, &GoneError{Profile: profile}
	}
	if !fsx.Exists(path) {
		return false, nil
	}
	removed := false
	err := fsx.UpdateKeep(path, 0o600, c.othersKept(), func(raw []byte) ([]byte, error) {
		removed = false
		data := Recoded(raw)
		var out []byte
		from := 0
		for _, one := range Assignments(data) {
			if fold(one.Name) == fold(name) {
				out, from, removed = append(out, data[from:one.Start]...), one.After(data), true
			}
		}
		if !removed {
			return raw, nil
		}
		return append(out, data[from:]...), nil
	})
	c.forgetDotenv(c.Profile())
	return removed && err == nil, err
}
