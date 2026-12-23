package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// ManagedDirEnv overrides the managed policy directory (default /etc/icebath).
	ManagedDirEnv = "ICEBATH_MANAGED_DIR"
	// ManagedSystemEnv identifies the package manager managing icebath (such as nixos or home-manager, or false/0/no/off/brew when unmanaged).
	ManagedSystemEnv = "ICEBATH_MANAGED"
)

// managedDefault is the default directory for administrator policy files.
const managedDefault = "/etc/icebath"

// managedMarker is the marker filename indicating a package-managed installation.
const managedMarker = ".managed"

// administrator is the fallback label for the managed config file when no declarer is present.
const administrator = "The administrator's config.yaml"

// pinsNamed returns the display name for the managed policy source.
func (c *Config) pinsNamed() string {
	if d, ok := c.Declarer(); ok {
		return strs.Filled(d.Settings, "The settings") + " of " + d.By
	}
	return administrator
}

// ManagedDir returns the active managed policy directory, or "" if it does not exist.
func ManagedDir() string {
	dir := strings.TrimSpace(os.Getenv(ManagedDirEnv))
	if dir == "" {
		dir = managedDefault
	}
	if !fsx.IsDir(dir) {
		return ""
	}
	return dir
}

// declaredFile is the metadata file inside ManagedDir identifying the declaring system (such as NixOS).
const declaredFile = "managed.json"

// Declarer describes an external system (such as NixOS or Home Manager) that generates managed configuration.
type Declarer struct {
	// By is the system name shown to users (for example, NixOS or Home Manager).
	By string `json:"by"`
	// Settings and Environment are the option paths where pinned settings and env vars are declared (for example, services.icebath.settings).
	Settings    string `json:"settings"`
	Environment string `json:"environment"`
	// Apply is the command that applies changes (for example, nixos-rebuild switch).
	Apply string `json:"apply"`
	// Enable is the option path used to enable or remove icebath (for example, services.icebath.enable).
	Enable string `json:"enable"`
}

// Declared reads managed.json from ManagedDir and returns the Declarer metadata if present.
func Declared() (Declarer, bool) {
	dir := ManagedDir()
	if dir == "" {
		return Declarer{}, false
	}
	data, err := os.ReadFile(filepath.Join(dir, declaredFile))
	if err != nil {
		return Declarer{}, false
	}
	var d Declarer
	if json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &d) != nil || strings.TrimSpace(d.By) == "" {
		return Declarer{}, false
	}
	d.By, d.Settings, d.Environment = strings.TrimSpace(d.By), strings.TrimSpace(d.Settings), strings.TrimSpace(d.Environment)
	d.Apply, d.Enable = strings.TrimSpace(d.Apply), strings.TrimSpace(d.Enable)
	return d, true
}

// Declarer returns the cached Declarer metadata for this Config reading.
func (c *Config) Declarer() (Declarer, bool) {
	found := keep(c.standing(), topic{kind: "declarer"}, func() declaredBy {
		d, ok := Declared()
		return declaredBy{declarer: d, ok: ok}
	})
	return found.declarer, found.ok
}

// declaredBy caches a Declarer lookup result.
type declaredBy struct {
	declarer Declarer
	ok       bool
}

// Pinner returns the policy authority label for sentence starts (the declarer name or "Your administrator").
func (c *Config) Pinner() string {
	if d, ok := c.Declarer(); ok {
		return d.By
	}
	return "Your administrator"
}

// pinLock constructs a LockedError for a key or variable pinned by ManagedDir.
func (c *Config) pinLock(key string, env bool) *LockedError {
	file := "config.yaml"
	if env {
		file = ".env"
	}
	if d, ok := c.Declarer(); ok {
		where := d.Settings
		if env {
			where = d.Environment
		}
		return &LockedError{Key: key, By: ByDeclaration, Source: d.By, Where: where, Command: d.Apply}
	}
	return &LockedError{Key: key, By: ByAdministrator, Source: c.managedSource(file)}
}

// adminFile caches parsed managed policy file data and its file version.
type adminFile struct {
	stamp   string
	settled bool
	values  map[string]any
	data    []byte
}

// managedDir returns the cached ManagedDir path for this Config reading.
func (c *Config) managedDir() string {
	return keep(c.standing(), topic{kind: "managed dir"}, ManagedDir)
}

// managedSource returns the display path for a named file in ManagedDir.
func (c *Config) managedSource(name string) string {
	if dir := c.managedDir(); dir != "" {
		return filepath.Join(dir, name)
	}
	return "the managed scope"
}

// adminRead reads, caches, and parses a managed policy file, notifying Fresh listeners on changes.
func (c *core) adminRead(path, kind string, parse func(data []byte) (map[string]any, error)) (map[string]any, string) {
	stamp, settled := fsx.Settled(path)
	key := path + "\x00" + kind
	if stamp == "" {
		// Notify freshness listeners if a previously cached managed file is removed.
		c.adminMu.Lock()
		defer c.adminMu.Unlock()
		if _, had := c.admin[key]; had {
			delete(c.admin, key)
			c.freshened("")
		}
		return nil, ""
	}
	c.adminMu.Lock()
	cached, ok := c.admin[key]
	c.adminMu.Unlock()
	if ok && cached.settled && cached.stamp == stamp {
		return cached.values, stamp
	}
	data, err := os.ReadFile(path)
	if err == nil {
		data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
		if !utf8.Valid(data) {
			err = errors.New("the file contains text that is not UTF-8")
		}
	}
	var values map[string]any
	if err == nil {
		values, err = parse(data)
	}
	if err != nil {
		if c.once("managed", path, stamp) {
			log.Warn().Str("path", path).Err(err).Msg("managed scope: failed to parse managed file, IGNORING it. Admin policy from this " +
				"file is NOT being applied. Fix and restart.")
		}
		values = nil
	}
	c.adminMu.Lock()
	defer c.adminMu.Unlock()
	was, had := c.admin[key]
	c.admin[key] = adminFile{stamp: stamp, settled: settled, values: values, data: data}
	// Notify freshness listeners before returning if file bytes changed.
	if !had || !bytes.Equal(was.data, data) {
		c.freshened("")
	}
	return values, stamp
}

// adminConfig parses the administrator's config.yaml, dropping nulls and expanding references against the admin .env and launch env.
func (c *core) adminConfig(data []byte) (map[string]any, error) {
	var doc any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if doc == nil {
		return map[string]any{}, nil
	}
	m, ok := plain(doc).(map[string]any)
	if !ok {
		return nil, &shapeError{kind: kindOf(doc)}
	}
	values, _ := c.expand(pinnable(m), c.pinLookup, pinPlace).(map[string]any)
	return values, nil
}

// pinLookup resolves a variable referenced in a managed pin against the administrator .env and launch environment.
// Blank values leave the reference unexpanded so the pin counts as unset.
func (c *core) pinLookup(name string) (string, bool) {
	if value, ok := c.loadedAdminEnv()[name]; ok {
		return value, strings.TrimSpace(value) != ""
	}
	value, ok := os.LookupEnv(name)
	return value, ok && strings.TrimSpace(value) != ""
}

// pinPlace describes where managed pin variables are resolved for warning messages.
func pinPlace() string {
	return "the administrator's .env or the launch environment"
}

// adminWritten parses the administrator's config.yaml preserving unexpanded ${...} references for display.
func adminWritten(data []byte) (map[string]any, error) {
	var doc any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if doc == nil {
		return map[string]any{}, nil
	}
	m, ok := plain(doc).(map[string]any)
	if !ok {
		return nil, &shapeError{kind: kindOf(doc)}
	}
	return pinnable(m), nil
}

// pinnable recursively removes nil values and resulting empty maps from a managed config map.
func pinnable(m map[string]any) map[string]any {
	out := map[string]any{}
	for key, value := range m {
		if value == nil {
			continue
		}
		if child, ok := value.(map[string]any); ok && len(child) > 0 {
			kept := pinnable(child)
			if len(kept) == 0 {
				continue
			}
			value = kept
		}
		out[key] = value
	}
	return out
}

// adminEnv parses the administrator's .env file.
func adminEnv(data []byte) (map[string]any, error) {
	read, err := ParseDotenv(data)
	out := make(map[string]any, len(read))
	for name, value := range read {
		out[name] = value
	}
	return out, err
}

// IgnoredPins returns the administrator settings file ignored by a Remote Config profile, or "" when none exists.
func (c *Config) IgnoredPins() string {
	dir := ManagedDir()
	if dir == "" || !c.remote() {
		return ""
	}
	if path := filepath.Join(dir, "config.yaml"); fsx.Exists(path) {
		return path
	}
	return ""
}

// Pins returns the administrator-pinned settings map, or nil if absent or using Remote Config.
func (c *Config) Pins() map[string]any {
	return keep(c.standing(), topic{kind: "pins"}, c.pins)
}

// pins reads and caches the effective managed config.yaml pins.
func (c *Config) pins() map[string]any {
	dir := c.managedDir()
	if dir == "" || c.remote() {
		return nil
	}
	path := filepath.Join(dir, "config.yaml")
	pins, stamp := c.adminRead(path, "read", c.adminConfig)
	// Mark as logged before walking pins, which may evaluate dynamic sections.
	if len(pins) > 0 && c.once("pins told", path, stamp) {
		c.tellPins(pins, c.writtenPins())
	}
	return pins
}

// writtenPins returns the raw managed config.yaml pins with ${...} references preserved.
func (c *Config) writtenPins() map[string]any {
	return keep(c.standing(), topic{kind: "written pins"}, func() map[string]any {
		dir := c.managedDir()
		if dir == "" || c.remote() {
			return nil
		}
		pins, _ := c.adminRead(filepath.Join(dir, "config.yaml"), "written", adminWritten)
		return pins
	})
}

// writtenPinAt returns the raw pinned value at key.
func (c *Config) writtenPinAt(key keyPath) (any, bool) {
	pins := c.writtenPins()
	if pins == nil || len(key.parts) == 0 {
		return nil, false
	}
	return lookup(pins, key)
}

// ManagedEnv returns a copy of the administrator .env variables.
func (c *Config) ManagedEnv() map[string]string {
	return maps.Clone(c.managedEnv())
}

// managedEnv returns the cached administrator .env variables for the current reading.
func (c *Config) managedEnv() map[string]string {
	return keep(c.standing(), topic{kind: "managed env"}, func() map[string]string {
		dir := c.managedDir()
		if dir == "" {
			return nil
		}
		values, _ := c.adminRead(filepath.Join(dir, ".env"), "env", adminEnv)
		out := make(map[string]string, len(values))
		for name, value := range values {
			out[name], _ = value.(string)
		}
		return out
	})
}

// loadedAdminEnv returns the administrator .env variables loaded at startup or last reload.
func (c *core) loadedAdminEnv() map[string]string {
	c.envMu.Lock()
	defer c.envMu.Unlock()
	if c.adminEnv == nil {
		c.adminEnv = (&Config{core: c}).ManagedEnv()
		if c.adminEnv == nil {
			c.adminEnv = map[string]string{}
		}
	}
	return c.adminEnv
}

// ManagedKeys returns sorted canonical keys for all administrator-pinned settings.
func (c *Config) ManagedKeys() []string {
	look := c.planner()
	var keys []string
	var walk func(m map[string]any, prefix string)
	walk = func(m map[string]any, prefix string) {
		for key, value := range m {
			if child, ok := value.(map[string]any); ok && len(child) > 0 {
				walk(child, prefix+escaped(key)+".")
				continue
			}
			keys = append(keys, look.path(prefix+escaped(key)).String())
		}
	}
	walk(c.Pins(), "")
	slices.Sort(keys)
	return slices.Compact(keys)
}

// pinnedAt returns the pinned value or subtree at key.
func (c *Config) pinnedAt(key keyPath) (any, bool) {
	pins := c.Pins()
	if pins == nil || len(key.parts) == 0 {
		return nil, false
	}
	return lookup(pins, key)
}

// pinned reports whether key or an ancestor is pinned to a non-map value.
func (c *Config) pinned(key keyPath) bool {
	pins := c.Pins()
	if pins == nil || len(key.parts) == 0 {
		return false
	}
	// A non-map ancestor or a leaf match means the key is pinned, while stopping at a missing map key means it is not.
	_, mapping := walked(pins, key).node.(map[string]any)
	return !mapping
}

// tellPins logs one-time warnings for invalid or unknown keys in managed config.yaml.
func (c *Config) tellPins(pins, written map[string]any) {
	values := c.Reading()
	var walk func(m, w map[string]any, prefix string)
	walk = func(m, w map[string]any, prefix string) {
		for _, name := range slices.Sorted(maps.Keys(m)) {
			key, value := prefix+name, m[name]
			if _, setting, ok := values.Setting(key); ok {
				// Logs the raw written value so expanded secret references are not exposed.
				shown := w[name]
				if _, err := setting.checked(value, false); err != nil && c.once("misfit", key, fmt.Sprint(shown)) {
					log.Warn().Msgf("%s has %s set to %v, but %s. Using the default (%v) instead.", c.pinsNamed(), key, shown,
						strs.Lower(err.Error()), setting.DefaultValue())
				}
				continue
			}
			if child, ok := value.(map[string]any); ok && values.holdsSettings(key) {
				inside, _ := w[name].(map[string]any)
				walk(child, inside, key+".")
				continue
			}
			if c.once("unknown pin", key) {
				log.Warn().Msg(c.pinsNamed() + " contains " + key + ", which is not a setting, so it is ignored")
			}
		}
	}
	walk(pins, written, "")
}

// holdsSettings reports whether key is an ancestor section of at least one registered setting.
func (c *Config) holdsSettings(key string) bool {
	for _, section := range c.Sections() {
		if same(section.Key, key, spelled) || below(section.Key, key, spelled) {
			return true
		}
		for _, setting := range section.Settings {
			if below(setting.Key, key, spelled) {
				return true
			}
		}
	}
	return false
}

// ManagedSystem returns the package manager managing settings (from ICEBATH_MANAGED or .managed), or "" if unmanaged.
func (c *Config) ManagedSystem() string {
	return keep(c.standing(), topic{kind: "managed system"}, c.managedSystem)
}

// managedSystem resolves the managing package manager from env or marker files.
func (c *Config) managedSystem() string {
	marker := strings.ToLower(strings.TrimSpace(os.Getenv(ManagedSystemEnv)))
	set := marker != ""
	// Checks the shared config directory first, then the active profile directory.
	for _, dir := range []string{c.dir, c.ProfileDir(c.Profile())} {
		if path := filepath.Join(dir, managedMarker); !set && fsx.Exists(path) {
			set = true
			if data, err := os.ReadFile(path); err == nil {
				marker = strings.ToLower(strings.TrimSpace(strings.ToValidUTF8(strings.ReplaceAll(string(data), "\r\n", "\n"), "�")))
			}
		}
	}
	switch marker {
	case "brew", "homebrew", "false", "0", "no", "off":
		return ""
	case "", "true", "1", "yes":
		if !set {
			return ""
		}
		return "nixos"
	}
	return marker
}

// Lock sources that prevent local setting edits.
const (
	ByAdministrator  = "administrator"
	ByRemote         = "remote"
	ByPackageManager = "package manager"
	// ByDeclaration indicates an external configuration generator such as NixOS.
	ByDeclaration = "declaration"
	// ByLaunch indicates a launch variable (LaunchOnly) of the setting that the server's environment or the .env beside the program sets.
	ByLaunch = "launch"
)

// LockedError indicates a setting cannot be edited locally because an external policy controls it.
type LockedError struct {
	Key string
	By  string
	// Source is the managed file, declarer, remote level, package manager, or launch variable.
	Source string
	// Where and Command store the declarer option path and apply command when By == ByDeclaration. When By == ByLaunch, Where names the
	// .env beside the program that sets the variable, and is empty for the server's environment.
	Where, Command string
}

// Reason returns the explanation suffix for why the setting is locked.
func (e *LockedError) Reason() string {
	switch e.By {
	case ByRemote:
		return "The " + e.Source + " level of the remote settings locks this."
	case ByPackageManager:
		return "This copy of icebath is managed by " + e.Source + ". Update settings through " + e.Source + "."
	case ByDeclaration:
		reason := e.Source + " declares this"
		if e.Where != "" {
			reason += " in " + e.Where
		}
		reason += ". Change it there"
		if e.Command != "" {
			reason += ", then run " + e.Command
		}
		return reason + "."
	case ByLaunch:
		where := "the server's environment"
		if e.Where != "" {
			where = e.Where
		}
		return e.Source + " in " + where + " sets this. Change or remove it there, then start the server again."
	}
	return "Your administrator sets this in " + e.Source + "."
}

// Refusal returns the full user-facing error message for the lock.
func (e *LockedError) Refusal() string {
	if e.By == ByPackageManager || e.Key == "" {
		return "Settings can't be changed here. " + e.Reason()
	}
	return e.Key + " can't be changed here. " + e.Reason()
}

func (e *LockedError) Error() string { return e.Refusal() }

// Lock returns a LockedError if key cannot be changed locally, or nil if writable.
func (c *Config) Lock(key string) *LockedError {
	look := c.planner()
	return c.lock(look, look.path(key))
}

// lock checks managed pins, managed env vars, package manager locks, and Remote Config locks for path.
func (c *Config) lock(look *finder, path keyPath) *LockedError {
	key := path.String()
	if c.pinned(path) {
		return c.pinLock(key, false)
	}
	_, setting, known := look.setting(key)
	if !known {
		setting, _, known = look.under(key)
	}
	if known && !setting.Internal {
		managed := c.managedEnv()
		for _, variable := range setting.Env {
			if _, ok := managed[variable]; ok {
				return c.pinLock(key, true)
			}
		}
		// A launch variable decides the setting while it is set, and a value written now would apply only once it is removed.
		for _, variable := range setting.Env {
			if LaunchOnly(variable) && c.Deployment(variable) != "" {
				return &LockedError{Key: key, By: ByLaunch, Source: variable, Where: c.launchFile(variable)}
			}
		}
		if system := c.ManagedSystem(); system != "" {
			return &LockedError{Key: key, By: ByPackageManager, Source: system}
		}
	}
	if store, err := c.reader(key); err == nil {
		if level := store.locked(path); level != "" {
			return &LockedError{Key: key, By: ByRemote, Source: level}
		}
	}
	return nil
}

// launchFile returns the .env beside the program when only that file sets the launch variable name, and "" when the server's
// environment does.
func (c *Config) launchFile(name string) string {
	taken, _ := c.launched(name)
	if strings.TrimSpace(os.Getenv(name)) != "" || strings.TrimSpace(taken) != "" {
		return ""
	}
	return ProjectEnvPath()
}

// envLock returns a LockedError if env var name is locked by a package manager or managed .env.
func (c *Config) envLock(name string) *LockedError {
	if system := c.ManagedSystem(); system != "" {
		return &LockedError{Key: name, By: ByPackageManager, Source: system}
	}
	if _, ok := c.managedEnv()[name]; ok {
		return c.pinLock(name, true)
	}
	return nil
}

// EditLock returns a LockedError if config files cannot be edited due to package management.
func (c *Config) EditLock() *LockedError {
	if system := c.ManagedSystem(); system != "" {
		return &LockedError{By: ByPackageManager, Source: system}
	}
	return nil
}

// pinValue validates a pinned value using the setting rules, falling back to the setting default on failure.
func pinValue(setting Setting, known bool, pin any) any {
	if !known {
		return pin
	}
	// Pins are not variable-expanded here, so unresolved references fall back to defaults.
	taken, ok := setting.taken(pin, false)
	if !ok {
		return setting.DefaultValue()
	}
	// Convert []any string lists to []string.
	if items, isList := taken.([]any); isList {
		if _, records := setting.Default.([]any); !records {
			list := make([]string, 0, len(items))
			for _, item := range items {
				if text, isText := item.(string); isText {
					list = append(list, text)
				}
			}
			return list
		}
	}
	return taken
}
