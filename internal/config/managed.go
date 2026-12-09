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

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Folder of the administrator's settings, for IT to name another than /etc/icebath
	ManagedDirEnv = "ICEBATH_MANAGED_DIR"
	// Package manager that installed icebath and keeps its settings, such as nixos or home-manager; false, 0, no, off or brew for none
	ManagedSystemEnv = "ICEBATH_MANAGED"
)

// Folder of the administrator's settings where no variable names one
const managedDefault = "/etc/icebath"

// File in the config folder naming the package manager that installed icebath, which the variable overrides
const managedMarker = ".managed"

// Name notices give the administrator's settings file where no system declares it
const administrator = "The administrator's config.yaml"

// Name notices give the administrator's settings: the option a system declares them in, otherwise the administrator's config.yaml
func (c *Config) pinsNamed() string {
	if d, ok := c.Declarer(); ok {
		return strs.Filled(d.Settings, "The settings") + " of " + d.By
	}
	return administrator
}

// Folder of the administrator's settings, empty when there is none: a config.yaml whose values pin settings over every profile's, and a .env
// whose variables win over every other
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

// File of the administrator's folder naming the system that writes the folder, such as the NixOS module of icebath, when no person does
const declaredFile = "managed.json"

// What declares the administrator's settings when a system writes their folder, as its managed.json says
type Declarer struct {
	// The system, as a user names it: NixOS, Home Manager
	By string `json:"by"`
	// Option the pinned settings are declared in, and the one the variables of the .env are, such as services.icebath.settings
	Settings    string `json:"settings"`
	Environment string `json:"environment"`
	// Command that puts a change of them in place, such as nixos-rebuild switch
	Apply string `json:"apply"`
	// Options that install icebath, which a user turns off to remove it, such as services.icebath.enable
	Enable string `json:"enable"`
}

// What declares the settings of the administrator's folder, false when the folder names no system or there is no folder: what the words of
// an install read, which know no profile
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

// What declares the administrator's settings as Declared finds it, looked for once for a reading
func (c *Config) Declarer() (Declarer, bool) {
	found := keep(c.standing(), topic{kind: "declarer"}, func() declaredBy {
		d, ok := Declared()
		return declaredBy{declarer: d, ok: ok}
	})
	return found.declarer, found.ok
}

// A declarer as it was looked for, and whether there was one
type declaredBy struct {
	declarer Declarer
	ok       bool
}

// Who sets what the administrator's folder pins, as a user reads it at the start of a sentence: the system that declares it, otherwise your
// administrator
func (c *Config) Pinner() string {
	if d, ok := c.Declarer(); ok {
		return d.By
	}
	return "Your administrator"
}

// Refusal of a change of the key that the administrator's folder pins, the variable of its .env when env, naming the system and its option
// where a system declares them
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

// One of the administrator's files as last read, by the version of the file it was read from and whether it was settled then, and the
// bytes it held
type adminFile struct {
	stamp   string
	settled bool
	values  map[string]any
	data    []byte
}

// Folder of the administrator's settings as ManagedDir finds it, looked for once for a reading
func (c *Config) managedDir() string {
	return keep(c.standing(), topic{kind: "managed dir"}, ManagedDir)
}

// File of the administrator's folder by name, a generic label when there is no folder
func (c *Config) managedSource(name string) string {
	if dir := c.managedDir(); dir != "" {
		return filepath.Join(dir, name)
	}
	return "the managed scope"
}

// Values of one of the administrator's files as parse reads them, kind naming that reading, and the version they were read from, read again
// only once it changes, or while it had changed too lately to tell. A file that does not read is told loudly and pins nothing
func (c *core) adminRead(path, kind string, parse func(data []byte) (map[string]any, error)) (map[string]any, string) {
	stamp, settled := fsx.Settled(path)
	key := path + "\x00" + kind
	if stamp == "" {
		// A file that went is told as one that changed, before anything reads what is left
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
			err = errors.New("the file holds text that is not UTF-8")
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
	// Other bytes than the last read found are told before anything reads what they gave
	if !had || !bytes.Equal(was.data, data) {
		c.freshened("")
	}
	return values, stamp
}

// Settings of the administrator's config.yaml: every name as the file spells it, matched as a key answers to any config.yaml's, nulls dropped
// since a null pins nothing, references read from this process's environment so a profile can't shadow a pinned value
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

// pinLookup looks up a variable that a pin names, in the administrator's .env first and otherwise in the environment icebath started in.
// A blank variable keeps its reference, so the pin that names it counts as not set (pinValue).
func (c *core) pinLookup(name string) (string, bool) {
	if value, ok := c.loadedAdminEnv()[name]; ok {
		return value, strings.TrimSpace(value) != ""
	}
	value, ok := os.LookupEnv(name)
	return value, ok && strings.TrimSpace(value) != ""
}

// pinPlace names where the variables of a pin are looked up, as a warning about one that is not set says it.
func pinPlace() string {
	return "the administrator's .env or the environment icebath started with"
}

// Settings of the administrator's config.yaml as adminConfig reads them, but as the file writes them, every reference kept: what a user is
// shown of a pinned value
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

// Mapping with its nulls dropped, with the sections they leave empty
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

// Variables of the administrator's .env, read as every .env is read
func adminEnv(data []byte) (map[string]any, error) {
	read, err := ParseDotenv(data)
	out := make(map[string]any, len(read))
	for name, value := range read {
		out[name] = value
	}
	return out, err
}

// IgnoredPins returns the file of the administrator's settings that a profile on Remote Config ignores, empty when there is none.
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

// Values the administrator pins over every profile's settings, none when there is no such file or the profile's settings come from Remote
// Config, which takes its locks from the plane alone. Values that no setting takes are told once for each version of the file. A reading
// reads them once
func (c *Config) Pins() map[string]any {
	return keep(c.standing(), topic{kind: "pins"}, c.pins)
}

// Values the administrator pins as the file is now
func (c *Config) pins() map[string]any {
	dir := c.managedDir()
	if dir == "" || c.remote() {
		return nil
	}
	path := filepath.Join(dir, "config.yaml")
	pins, stamp := c.adminRead(path, "read", c.adminConfig)
	// Marked told before the walk, which asks sections that read pins themselves
	if len(pins) > 0 && c.once("pins told", path, stamp) {
		c.tellPins(pins, c.writtenPins())
	}
	return pins
}

// Values the administrator pins as the file writes them, every reference kept, as Pins finds them otherwise: what Written reads. A reading
// reads them once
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

// Value the administrator pins under the key as the file writes it, as pinnedAt finds the value read
func (c *Config) writtenPinAt(key keyPath) (any, bool) {
	pins := c.writtenPins()
	if pins == nil || len(key.parts) == 0 {
		return nil, false
	}
	return lookup(pins, key)
}

// Variables the administrator sets for every profile, over every other, as the file is now: for a reading, as it was the first time the
// reading read it
func (c *Config) ManagedEnv() map[string]string {
	return maps.Clone(c.managedEnv())
}

// Variables the administrator sets as ManagedEnv gives them, the map a reading keeps, which is read and never changed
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

// Variables of the administrator's .env as icebath loaded it, at its start or as its settings were last read again: what variables are read
// through, as a fixed file needs a restart to apply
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

// Keys the administrator pins, each to the value at its end, the parts icebath declares spelled as declared, sorted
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

// Value the administrator pins under the key, a mapping when they pin keys below it, false when they pin nothing there or for no key
func (c *Config) pinnedAt(key keyPath) (any, bool) {
	pins := c.Pins()
	if pins == nil || len(key.parts) == 0 {
		return nil, false
	}
	return lookup(pins, key)
}

// Whether the administrator pins the key itself or a key above it to a value rather than a mapping of values
func (c *Config) pinned(key keyPath) bool {
	pins := c.Pins()
	if pins == nil || len(key.parts) == 0 {
		return false
	}
	// The walk stops at a value above the key that is no mapping, or reaches the key: either way the administrator pins a value there
	// rather than a mapping of values. It stops at a mapping that holds no name the next part answers to, which pins nothing there
	_, mapping := walked(pins, key).node.(map[string]any)
	return !mapping
}

// Tells once each value the administrator pins that no setting takes, or that the setting it is for refuses. Every key is looked up in one
// reading, the sections that come and go made once for all of them
func (c *Config) tellPins(pins, written map[string]any) {
	values := c.Reading()
	var walk func(m, w map[string]any, prefix string)
	walk = func(m, w map[string]any, prefix string) {
		for _, name := range slices.Sorted(maps.Keys(m)) {
			key, value := prefix+name, m[name]
			if _, setting, ok := values.Setting(key); ok {
				// The value is said as the file writes it, never with the variable a reference in it names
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

// Whether a key is a section above at least one setting, its parts answering to declared ones in any case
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

// Package manager that installed icebath and keeps its settings, from ICEBATH_MANAGED or the marker in the config folder, empty when none does.
// A reading looks for it once
func (c *Config) ManagedSystem() string {
	return keep(c.standing(), topic{kind: "managed system"}, c.managedSystem)
}

// Package manager that keeps the settings as the variable and the markers say now
func (c *Config) managedSystem() string {
	marker := strings.ToLower(strings.TrimSpace(os.Getenv(ManagedSystemEnv)))
	set := marker != ""
	// The marker of the config folder, otherwise of the profile's folder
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

// Who decides a key that can't be changed here
const (
	ByAdministrator  = "administrator"
	ByRemote         = "remote"
	ByPackageManager = "package manager"
	// A system that declares the administrator's settings, such as NixOS
	ByDeclaration = "declaration"
)

// Change refused because something above the user decides the key: the administrator's pins, a system that declares them, a level of
// Remote Config, or the package manager that installed icebath
type LockedError struct {
	Key string
	By  string
	// File of the administrator's that pins it, the system that declares it, the level of Remote Config that locks it, or the package
	// manager that keeps the settings
	Source string
	// Option of the system the key is declared in, and the command that puts a change of it in place, for a key a system declares
	Where, Command string
}

// Why the key can't be changed, as the refusal ends
func (e *LockedError) Reason() string {
	switch e.By {
	case ByRemote:
		return "The " + e.Source + " level of the remote settings locks this."
	case ByPackageManager:
		return "This copy of icebath is managed by " + e.Source + ", which keeps its settings. Change them through " + e.Source + "."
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
	}
	return "Your administrator sets this in " + e.Source + "."
}

// Refusal of a change of the key, or of the settings as a whole for a lock that names no key
func (e *LockedError) Refusal() string {
	if e.By == ByPackageManager || e.Key == "" {
		return "Settings can't be changed here. " + e.Reason()
	}
	return e.Key + " can't be changed here. " + e.Reason()
}

func (e *LockedError) Error() string { return e.Refusal() }

// Why the key can't be changed here, nil when it can: the administrator pins it, a level of Remote Config locks it, or, for a setting a person
// changes or a part of a table setting, the administrator sets a variable the setting reads or the package manager that installed icebath
// keeps the settings
func (c *Config) Lock(key string) *LockedError {
	look := c.planner()
	return c.lock(look, look.path(key))
}

// Why the key as the settings keep it can't be changed here, nil when it can, its setting found through the finder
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

// Why the variable can't be written to or removed from the profile's .env, nil when it can: the package manager that installed icebath keeps
// the settings, or the administrator's .env sets it
func (c *Config) envLock(name string) *LockedError {
	if system := c.ManagedSystem(); system != "" {
		return &LockedError{Key: name, By: ByPackageManager, Source: system}
	}
	if _, ok := c.managedEnv()[name]; ok {
		return c.pinLock(name, true)
	}
	return nil
}

// Refuses an edit of a config file of an install a package manager keeps, nil when it can be edited
func (c *Config) EditLock() *LockedError {
	if system := c.ManagedSystem(); system != "" {
		return &LockedError{By: ByPackageManager, Source: system}
	}
	return nil
}

// Value of a pin as the setting takes it, its default when the setting refuses it
func pinValue(setting Setting, known bool, pin any) any {
	if !known {
		return pin
	}
	// A pin is judged by the one rule, as a file's value is. Its text is what the administrator gives: no variable is read into it, so a
	// reference left in it sets nothing
	taken, ok := setting.taken(pin, false)
	if !ok {
		return setting.DefaultValue()
	}
	// A pinned list of text is handed out as a list of text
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
