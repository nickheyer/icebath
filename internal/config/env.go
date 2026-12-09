package config

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config/credential"
	"github.com/nickheyer/icebath/v2/internal/config/remote"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Variables a profile reads beyond its .env and this process's own, such as those the secret stores of its settings supply: what its
// settings, credentials and commands see
type Environment interface {
	// Value of the variable for the profile of the settings, and whether it has one
	Lookup(c *Config, name string) (string, bool)
	// Every variable of the profile
	Environ(c *Config) map[string]string
	// Store that supplied the variable, as a user reads its name, empty for one of the .env or of this process
	Origin(c *Config, name string) string
}

// Name a variable can have
var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Variables every process started with the environment of a profile carries, so an icebath it runs works in the same folder on the same
// profile, whatever profile another window or process is on: the folder of icebath's settings and profiles, and the profile
const (
	HomeVariable    = "ICEBATH_HOME"
	ProfileVariable = "ICEBATH_PROFILE"
	// Profile on the server of another computer the window an icebath was started from is on, which the icebath it started opens its own
	// window on when it reaches the same server
	WindowVariable = "ICEBATH_WINDOW_PROFILE"
	// Profile whose environment this process was started with, so another profile served by the same process never reads its secrets
	EnvironVariable = "ICEBATH_ENVIRON_PROFILE"
)

// Variables a process started for the profile of the settings carries: the folder of icebath's settings and profiles, the profile, and
// the marker naming it as that profile's environment, none when the settings are of no profile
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

// Whether the name can name a variable
func EnvName(name string) bool {
	return envName.MatchString(name)
}

// Variables the .env writer refuses: those that steer what programs run and how, and icebath's own location and safety
var unwritable = map[string]bool{
	"LD_PRELOAD": true, "LD_LIBRARY_PATH": true, "LD_AUDIT": true, "LD_DEBUG": true, "DYLD_INSERT_LIBRARIES": true, "DYLD_LIBRARY_PATH": true,
	"DYLD_FRAMEWORK_PATH": true, "DYLD_FALLBACK_LIBRARY_PATH": true, "DYLD_FALLBACK_FRAMEWORK_PATH": true, "PYTHONPATH": true, "PYTHONHOME": true,
	"PYTHONSTARTUP": true, "PYTHONUSERBASE": true, "PYTHONEXECUTABLE": true, "PYTHONNOUSERSITE": true, "PYTHONBREAKPOINT": true,
	"PYTHONCASEOK": true, "NODE_OPTIONS": true, "NODE_PATH": true, "PERL5OPT": true, "PERL5LIB": true, "PERLLIB": true, "RUBYOPT": true,
	"RUBYLIB": true, "CLASSPATH": true, "JAVA_TOOL_OPTIONS": true, "_JAVA_OPTIONS": true, "JDK_JAVA_OPTIONS": true, "GOFLAGS": true,
	"RUSTFLAGS": true, "PATH": true, "SHELL": true, "BROWSER": true, "EDITOR": true, "VISUAL": true, "PAGER": true, "MANPAGER": true,
	"GIT_SSH_COMMAND": true, "GIT_EXEC_PATH": true, "GIT_SHELL": true, "GIT_SSH": true, "GIT_ASKPASS": true, "SSH_ASKPASS": true,
	"SUDO_ASKPASS": true, "GIT_EDITOR": true, "GIT_SEQUENCE_EDITOR": true, "GIT_PAGER": true, "GIT_EXTERNAL_DIFF": true, "GIT_PROXY_COMMAND": true,
	"GIT_TEMPLATE_DIR": true, "GIT_DIR": true, "BASH_ENV": true, "ENV": true, "ZDOTDIR": true, "PROMPT_COMMAND": true, "VIMINIT": true,
	"EXINIT": true, HomeVariable: true, ProfileVariable: true, WindowVariable: true, "ICEBATH_CONFIG": true, "ICEBATH_ENV": true,
	"ICEBATH_CONFIG_PATH": true, "ICEBATH_ENV_PATH": true, "ICEBATH_OPTIONAL_MCPS": true, "ICEBATH_YOLO_MODE": true, "ICEBATH_ACCEPT_HOOKS": true,
	"ICEBATH_REDACT_SECRETS": true, "ICEBATH_INTERACTIVE": true, "ICEBATH_EXEC_ASK": true, "ICEBATH_GATEWAY_SESSION": true,
	"ICEBATH_CRON_SESSION": true, "ICEBATH_SINGLE_QUERY_SESSION": true, "ICEBATH_SESSION_KEY": true, "ICEBATH_SESSION_PLATFORM": true,
	"ICEBATH_RUNTIME_DIR": true, "ICEBATH_LAZY_INSTALLS": true, EnvironVariable: true, ManagedDirEnv: true, ManagedSystemEnv: true,
	BackendEnv: true, remote.URLEnv: true, remote.InstanceEnv: true,
}

// Variables that belong only to the process launch or deployment and are refused in any case by the .env writer and never read from a
// profile's .env or a secret store
var launchOnlyNames = map[string]bool{
	HomeVariable:       true,
	ProfileVariable:    true,
	EnvironVariable:    true,
	ManagedDirEnv:      true,
	ManagedSystemEnv:   true,
	BackendEnv:         true,
	remote.URLEnv:      true,
	remote.InstanceEnv: true,
}

// LaunchOnly reports whether the variable belongs only to the process launch or the deployment: refused in any case by the .env writer,
// and never read from a profile's .env or a secret store
func LaunchOnly(name string) bool {
	return launchOnlyNames[strings.ToUpper(name)]
}

func fold(name string) string {
	if runtime.GOOS == "windows" {
		return strings.ToUpper(name)
	}
	return name
}

// Families of names the .env writer refuses every member of
var unwritablePrefixes = []string{"LD_", "DYLD_", "GIT_CONFIG_"}

// Endings of names whose values go out as credentials, in HTTP headers among other places
var credentialEndings = []string{"_API_KEY", "_TOKEN", "_SECRET", "_KEY", "_PASSWORD", "_PASSWD"}

// Whether the variable holds a credential, by its name
func Credential(name string) bool {
	return slices.ContainsFunc(credentialEndings, func(ending string) bool { return strings.HasSuffix(name, ending) })
}

// Reads the variables of every profile through the environment from now on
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

// Settings of the same profile whose variables come from its .env and this process alone: what an Environment reads its own settings
// through
func (c *Config) Plain() *Config {
	return &Config{core: c.core, profile: c.profile, plain: true, making: c.making, batch: c.batch}
}

// Value of the variable for the profile: what the administrator's .env sets, otherwise what the stores of its settings supply, otherwise
// its .env, otherwise this process's environment, otherwise the files that fill in what neither sets. A reading looks each variable up once
func (c *Config) LookupEnv(name string) (string, bool) {
	if kept := c.standing(); kept != nil {
		found := keep(kept, topic{kind: "variable", name: name}, func() lookedUp {
			value, ok := c.lookupEnv(name)
			return lookedUp{value: value, ok: ok}
		})
		return found.value, found.ok
	}
	return c.lookupEnv(name)
}

// Value of a variable as it was looked up, and whether there was one
type lookedUp struct {
	value string
	ok    bool
}

// Value of the variable for the profile as LookupEnv finds it now
func (c *Config) lookupEnv(name string) (string, bool) {
	// Launch-only variables never come from a profile's .env or a secret store
	if LaunchOnly(name) {
		switch strings.ToUpper(name) {
		case HomeVariable, ProfileVariable, EnvironVariable:
			if value, ok := c.Carried()[fold(name)]; ok {
				return value, true
			}
			return os.LookupEnv(name)
		case ManagedDirEnv, ManagedSystemEnv:
			return os.LookupEnv(name)
		case BackendEnv, remote.URLEnv, remote.InstanceEnv:
			value := c.Deployment(fold(name))
			return value, value != ""
		}
	}
	if value, ok := c.loadedAdminEnv()[name]; ok {
		return value, true
	}
	if environment := c.layer(); environment != nil {
		return environment.Lookup(c, name)
	}
	if value, ok := c.Dotenv()[name]; ok {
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

// Shared reports whether every profile shares the variable: one of this computer, one of icebath's own running, or one a setting kept once
// for every profile reads.
func (c *Config) Shared(name string) bool {
	if proc.Machined(name) {
		return true
	}
	folded := fold(name)
	if strings.HasPrefix(folded, "XDG_") {
		return true
	}
	switch folded {
	case "SSL_CERT_FILE", "SSL_CERT_DIR", WindowVariable:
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

// Whether this process was started with the environment of another profile of the same settings folder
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

// LookupProcess returns the value of the variable in this process's environment as the profile may read it: none when this process was
// started with the environment of another profile of the same folder and the variable is not one every profile shares.
func (c *Config) LookupProcess(name string) (string, bool) {
	if c.foreignEnviron() && !c.Shared(name) {
		return "", false
	}
	return os.LookupEnv(name)
}

// ProcessEnv returns this process's environment as the profile may read it, keeping only variables every profile shares when this process
// was started with the environment of another profile of the same folder.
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

// Value of the variable for the profile, empty when it has none
func (c *Config) Getenv(name string) string {
	value, _ := c.LookupEnv(name)
	return value
}

// Value of the variable for the profile with the name as this computer keeps it: what work done here for a profile reads, such as the
// proxy of a sign-in run in a window or a terminal. For no name, or a profile this computer keeps none of, such as one of a server on
// another computer, this computer's own value, never another profile's
func (c *Config) EnvOf(profile, name string) string {
	if profile != "" && c.Exists(profile) {
		return c.In(profile).Getenv(name)
	}
	return c.Computer(name)
}

// Value of the variable on this computer whatever profile: what the administrator's .env sets, otherwise this process's environment
func (c *Config) Computer(name string) string {
	if value, ok := c.loadedAdminEnv()[name]; ok {
		return value
	}
	return os.Getenv(name)
}

// Value of the setting the variable sets, which reads the variable before its file, otherwise of the variable alone when no setting names
// it: how features that share a credential, such as a key a web backend and a browser service both use, find it by the variable that holds
// it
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

// Every variable of the profile: this process's with the files that fill in what it leaves unset, its .env over them, what the stores of
// its settings supply over all of those, and what the administrator's .env sets over everything, then the deployment and carried variables
func (c *Config) Environ() map[string]string {
	var out map[string]string
	if environment := c.layer(); environment != nil {
		out = environment.Environ(c)
	} else {
		over, fill := c.Layers()
		out = maps.Clone(fill)
		maps.Copy(out, c.ProcessEnv())
		maps.Copy(out, over)
		maps.Copy(out, c.Dotenv())
	}
	if out == nil {
		out = map[string]string{}
	}
	maps.Copy(out, c.loadedAdminEnv())
	// Launch-only variables never come from a profile's .env or a store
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

// Store that supplied the variable for the profile: your administrator, or the system that declares it, for one the administrator's .env
// sets, empty for its .env and this process's environment
func (c *Config) EnvOrigin(name string) string {
	if _, ok := c.loadedAdminEnv()[name]; ok {
		return strs.Lower(c.Pinner())
	}
	if environment := c.layer(); environment != nil {
		return environment.Origin(c, name)
	}
	return ""
}

// Variable naming a 1Password service account token, which, once the shell or the profile's .env sets it, leaves the profile's .op.env unread
const opToken = "OP_SERVICE_ACCOUNT_TOKEN"

// File of the profile folder whose variables fill in those neither the shell nor the .env set, such as a 1Password service account token
const opFile = ".op.env"

// .env beside the icebath program, the variables of an install that every profile reads. Empty when the program can't be found
func ProjectEnvPath() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return filepath.Join(filepath.Dir(fsx.Resolved(exe)), ".env")
}

// Variables the profile has beside its .env and this process's, read again whenever one of their files changes: over, those of the .env
// beside the icebath program when the profile has no .env, which then stand over this process's as the profile's own would; fill, those that
// fill in what neither the shell nor the .env sets: the profile's .op.env, unless either already sets a 1Password service account token,
// then the .env beside the program. A reading reads them once
func (c *Config) Layers() (over, fill map[string]string) {
	read := keep(c.standing(), topic{kind: "layers"}, c.loadLayers)
	return read.over, read.fill
}

// Variables the profile has beside its .env and this process's as Layers gives them, read again when the profile's .env, its .op.env or
// the program's .env changed since they were read, or one of them had changed too lately to tell then
func (c *Config) loadLayers() envLayers {
	name := c.Profile()
	path := c.EnvPath()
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
		log.Warn().Str("path", project).Err(err).Msg("The .env beside icebath could not be read, so its variables are skipped")
	}
	c.tellMalformed(project, version(project))
	over, fill := map[string]string{}, map[string]string{}
	if path != "" {
		dotenv, _ := ReadDotenv(path)
		if tok, _ := c.LookupProcess(opToken); tok == "" && dotenv[opToken] == "" {
			vars, err := ReadDotenv(op)
			if err != nil && c.once("dotenv", op, version(op)) {
				log.Warn().Err(err).Msg("The profile's .op.env could not be read, so its variables are skipped")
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
	// Other variables than the last read found are told before the lock is let go and anything reads them
	if was, ok := c.layers[name]; !ok || !maps.Equal(was.over, over) || !maps.Equal(was.fill, fill) {
		defer c.core.freshened(name)
	}
	c.layers[name] = envLayers{over: over, fill: fill, stamp: stamp, settled: settled}
	return c.layers[name]
}

// Variables beside a profile's .env as last read, the versions of their files then, and whether every one was settled then
type envLayers struct {
	over, fill map[string]string
	stamp      string
	settled    bool
}

// Variables of this process as a map, the first of a repeated name winning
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

// .env of the profile, the variables only it reads, kept beside its config.yaml
func (c *Config) EnvPath() string {
	name := c.Profile()
	if name == "" {
		return ""
	}
	return filepath.Join(c.ProfileDir(name), ".env")
}

// .env of a profile as last read, by the version of the file it was read from and whether it was settled then
type envFile struct {
	stamp   string
	settled bool
	values  map[string]string
}

// Variables the profile's .env assigns, read again whenever the version of the file changes. Read once for a reading
func (c *Config) Dotenv() map[string]string {
	path := c.EnvPath()
	if path == "" {
		return nil
	}
	return keep(c.standing(), topic{kind: "dotenv", name: path}, func() map[string]string { return c.loadDotenv(path) })
}

// Variables the .env at the path assigns, read again whenever the version of the file changes or it had changed too lately to tell
func (c *Config) loadDotenv(path string) map[string]string {
	stamp, settled := fsx.Settled(path)
	c.envMu.Lock()
	defer c.envMu.Unlock()
	if read, ok := c.dotenvs[path]; ok && read.settled && read.stamp == stamp {
		return read.values
	}
	read, err := ReadDotenv(path)
	if err != nil && c.once("dotenv", path, stamp) {
		log.Warn().Str("path", path).Err(err).Msg("The profile's .env could not be read, so its variables are skipped")
	}
	c.tellMalformed(path, stamp)
	// Other variables than the last read found are told before the lock is let go and anything reads them
	if was, ok := c.dotenvs[path]; !ok || !maps.Equal(was.values, read) {
		defer c.core.freshened(c.core.profileOfFile(path))
	}
	c.dotenvs[path] = envFile{stamp: stamp, settled: settled, values: read}
	return read
}

// Tells once for this version of the .env at the path which of its lines can't be read as a variable, which set nothing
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
		log.Warn().Str("path", path).Msgf("Line %d of %s can't be read as NAME=value, so it sets nothing. Close every quote, and put "+
			"nothing after a closing quote but a comment.", lines[0], path)
		return
	}
	numbers := make([]string, len(lines))
	for i, line := range lines {
		numbers[i] = strconv.Itoa(line)
	}
	log.Warn().Str("path", path).Msgf("Lines %s of %s can't be read as NAME=value, so they set nothing. Close every quote, and put "+
		"nothing after a closing quote but a comment.", strings.Join(numbers, ", "), path)
}

// Setting whose pin lets a profile start with a .env it may not read: the administrator decides where commands run, so the variables the
// profile keeps for its own backend are not needed
const pinnedBackend = "terminal.backend"

// Why the profile can't start on its .env, nil when it reads or is not there: a file that does not read stops it, unless the file is one it
// may not read and the administrator pins terminal.backend, which loads it as absent and says so once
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
		return fmt.Errorf("The keys file %s can't be read: %v. %s", path, err, readFix(err))
	}
	// Told as the read of this version of the file would tell it, so it is said once
	if c.once("dotenv", path, version(path)) {
		log.Warn().Msgf("Cannot read %s. Managed scope pins terminal.backend, so it loads as absent", path)
	}
	return nil
}

// Forgets the variables read for the profile, every profile's and the administrator's for no name, so they are read again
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

// Names of variables that start a program of icebath's, such as the command and arguments of a provider that runs a program of its own,
// which the .env writer refuses as it refuses PATH: what the provider host tells
func (c *Config) Launching(names func() []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.launching = names
}

// Why a variable can't be written to the .env at the path, nil when it can
func (c *Config) envWritable(name, path string) error {
	if !EnvName(name) {
		return fmt.Errorf("%q can't be the name of a variable. A name is letters, digits and underscores, and does not start with a digit.", name)
	}
	c.mu.RLock()
	launching := c.launching
	c.mu.RUnlock()
	folded := fold(name)
	launches := launching != nil && slices.ContainsFunc(launching(), func(launch string) bool { return fold(launch) == folded })
	if LaunchOnly(name) || launches || unwritable[folded] || slices.ContainsFunc(unwritablePrefixes, func(prefix string) bool { return strings.HasPrefix(folded, prefix) }) {
		return fmt.Errorf("icebath does not save %s for you, because the variable changes how programs start or where icebath keeps its files and "+
			"what it allows. To set it anyway, edit %s yourself.", name, filepath.Clean(path))
	}
	return nil
}

// declaresSecret reports whether any registered setting with Secret set names the variable in its Env.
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

// Refusal of a write of the profile's .env the administrator's .env or a package manager decides
func envRefusal(locked *LockedError) error {
	return errors.New(locked.Refusal())
}

// Saves the variable in the profile's .env, replacing the first assignment of it and removing any later ones under the lock beside the file,
// keeping the file's mode without bits for others unless something else decides modes. Refuses masks and cleans controls/non-ASCII via
// credential.EnvRefusal and credential.EnvValue.
func (c *Config) SaveEnv(name, value string) error {
	c.readAgain()
	defer c.readAgain()
	path := c.EnvPath()
	if path == "" {
		return errors.New("No profile is active, so there is no .env file to save to.")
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

// Puts the variable of the profile's .env back as it was before a write that did not happen: the value it held then, written as it was
// without the refusal of a mask and the cleaning of a new value, or no assignment of it at all when it held none
func (c *Config) RestoreEnv(name, value string, had bool) error {
	if !had {
		_, err := c.RemoveEnv(name)
		return err
	}
	c.readAgain()
	defer c.readAgain()
	path := c.EnvPath()
	if path == "" {
		return errors.New("No profile is active, so there is no .env file to save to.")
	}
	if c.Ignored() {
		return &IgnoredError{}
	}
	if locked := c.envLock(name); locked != nil {
		return envRefusal(locked)
	}
	if !EnvName(name) {
		return fmt.Errorf("%q can't be the name of a variable. A name is letters, digits and underscores, and does not start with a digit.", name)
	}
	if profile := c.Profile(); profile != "" && profile != defaultProfile && !fsx.IsDir(filepath.Dir(path)) {
		return &GoneError{Profile: profile}
	}
	return c.writeEnv(path, name, value)
}

// Writes the variable into the .env at the path under the lock beside the file, replacing the first assignment of it and removing any
// later ones, and reads the profile's variables again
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
			// A file of nothing but its byte order mark takes the line right after the mark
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

// Removes every assignment of the variable from the profile's .env under the lock beside the file, keeping its mode without bits for
// others unless something else decides modes; reports whether any was removed.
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
		return false, fmt.Errorf("%q can't be the name of a variable. A name is letters, digits and underscores, and does not start with a digit.", name)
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
