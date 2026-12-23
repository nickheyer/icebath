package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config/credential"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// defaultProfileName is the built-in default profile, listed first by Profiles.
const defaultProfileName = "default"

// Held describes where Hold stored a secret and what value the caller should write to config.yaml.
type Held struct {
	// Variable is the .env variable name storing the secret.
	Variable string
	// Kept is the ${Variable} reference to store in config.yaml, or nil if the setting reads Variable directly.
	Kept any
	// Profiles lists the profiles with .env files that received the secret.
	Profiles []string
	// Warning stores any credential sanitization warning.
	Warning string
}

// Hold stores a credential for key in .env instead of config.yaml and returns the reference or nil to write to config.
// For global settings, it updates all eligible profiles and rolls back on failure.
func (c *Config) Hold(key, value string) (Held, error) {
	own := c.Key(key)
	value = strings.TrimFunc(value, strs.Space)
	switch {
	case value == "":
		return Held{}, fmt.Errorf("No key value provided for %s, nothing saved.", own)
	case Reference(value):
		return Held{Variable: value[2 : len(value)-1], Kept: value}, nil
	case Referencing(value):
		return Held{Kept: value}, nil
	}
	if c.Ignored() {
		return Held{}, &IgnoredError{}
	}
	_, setting, whole := c.Setting(key)
	// A launch variable is never written to a keys file, so the value of its setting gets a variable of its own, read through a reference.
	reads := whole && len(setting.Env) > 0 && EnvName(setting.Env[0]) && !LaunchOnly(setting.Env[0])
	// Reject masked copies of stored credentials and sanitize invalid characters.
	var stored []string
	if reads {
		stored = append(stored, c.Getenv(setting.Env[0]))
	}
	if text, ok := c.Stored(own).(string); ok {
		stored = append(stored, text)
		if Reference(text) {
			if name := referenced(text[2 : len(text)-1]); name != "" {
				stored = append(stored, c.Getenv(name))
			}
		}
	}
	if err := credential.EnvRefusal(own, value, true, stored...); err != nil {
		return Held{}, err
	}
	value, warning := credential.EnvValue(own, value, true)
	if strings.TrimFunc(value, strs.Space) == "" {
		return Held{}, fmt.Errorf("No valid characters remain in the key value for %s, nothing saved.", own)
	}
	if warning != "" {
		log.Warn().Msg(strings.TrimSpace(warning))
	}
	// Validates the config write before modifying any .env files.
	var probe any
	if !reads {
		probe = "${" + credential.Variable(own) + "}"
	}
	if err := c.refusal(key, probe); err != nil {
		return Held{}, err
	}
	profiles := []string{c.Profile()}
	if c.Global(key) {
		names, err := c.profileNames()
		if err != nil {
			return Held{}, fmt.Errorf("Failed to save key because %s applies to all profiles and the profiles directory is unreadable: %v.", own, err)
		}
		profiles = names
	}
	targets := make([]*Config, len(profiles))
	for i, profile := range profiles {
		targets[i] = c.In(profile)
		// Uses the caller's Config for the active profile so session overlays are included in reader checks.
		if profile == c.Profile() {
			targets[i] = c
		}
	}
	held := Held{Profiles: profiles, Warning: warning}
	if reads {
		held.Variable = setting.Env[0]
		// Skip profiles already sourcing this setting from another environment variable.
		targets, held.Profiles = fileReaders(c, targets, profiles, setting)
	} else {
		held.Variable = c.variableFor(targets, own, value)
		held.Kept = "${" + held.Variable + "}"
	}
	var saved []saving
	for _, target := range targets {
		was, had := target.Dotenv()[held.Variable]
		if err := target.SaveEnv(held.Variable, value); err != nil {
			return Held{}, putBack(err, held.Variable, saved)
		}
		saved = append(saved, saving{target: target, was: was, had: had})
		// Fail if a higher-priority source overrides the .env variable.
		if origin := target.EnvOrigin(held.Variable); origin != "" {
			return Held{}, putBack(fmt.Errorf("%s is set by %s, which overrides %s, so nothing was saved. Update %s there instead.",
				held.Variable, origin, filepath.Clean(target.EnvPath()), held.Variable), held.Variable, saved)
		}
	}
	return held, nil
}

// fileReaders filters targets to profiles that read the setting from config.yaml or share the same .env variable value.
func fileReaders(c *Config, targets []*Config, profiles []string, setting Setting) ([]*Config, []string) {
	name := setting.Env[0]
	shared, sharing := c.Dotenv()[name]
	var kept []*Config
	var names []string
	for i, target := range targets {
		if target != c {
			source, variable := target.Source(setting)
			if source == FromEnvironment && !(sharing && variable == name && heldAlike(target, name, shared)) {
				continue
			}
		}
		kept, names = append(kept, target), append(names, profiles[i])
	}
	return kept, names
}

// heldAlike reports whether target's .env defines name with value and no higher-priority source overrides it.
func heldAlike(target *Config, name, value string) bool {
	held, ok := target.Dotenv()[name]
	return ok && held == value && target.EnvOrigin(name) == ""
}

// saving records a profile's prior .env state for rollback.
type saving struct {
	target *Config
	was    string
	had    bool
}

// putBack restores all modified .env files in reverse order and joins any rollback errors with err.
func putBack(err error, name string, saved []saving) error {
	var undone []error
	for _, s := range slices.Backward(saved) {
		if failed := s.target.RestoreEnv(name, s.was, s.had); failed != nil {
			undone = append(undone, failed)
		}
	}
	if len(undone) == 0 {
		return err
	}
	return errors.Join(append([]error{err}, undone...)...)
}

// variableFor chooses a .env variable name for key, reusing an existing reference or finding an unused _N suffix.
func (c *Config) variableFor(targets []*Config, own, value string) string {
	name := credential.Variable(own)
	if current, ok := c.Stored(own).(string); ok && Reference(current) {
		if reading := current[2 : len(current)-1]; ownVariable(name, reading) && holdable(targets, own, reading, value, false) {
			return reading
		}
	}
	if holdable(targets, own, name, value, false) {
		return name
	}
	for n := 2; ; n++ {
		if next := name + "_" + strconv.Itoa(n); holdable(targets, own, next, value, true) {
			return next
		}
	}
}

// ownVariable reports whether variable matches name or name with a numeric suffix (_2, _3, ...).
func ownVariable(name, variable string) bool {
	if variable == name {
		return true
	}
	number, ok := strings.CutPrefix(variable, name+"_")
	n, err := strconv.Atoi(number)
	return ok && err == nil && n >= 2 && strconv.Itoa(n) == number
}

// holdable reports whether variable can store value across all targets without overriding another reader or higher-priority source.
func holdable(targets []*Config, own, variable, value string, fresh bool) bool {
	for _, target := range targets {
		if target.EnvOrigin(variable) != "" {
			return false
		}
		readers := target.Readers(variable)
		others := slices.DeleteFunc(slices.Clone(readers), func(key string) bool { return key == own })
		held, holds := target.Dotenv()[variable]
		changed := holds && held != value
		switch {
		case fresh && len(others) > 0:
			return false
		case fresh && changed && len(others) == len(readers):
			return false
		case changed && len(others) > 0:
			return false
		}
	}
	return true
}

// Readers returns sorted config keys referencing variable name via ${name} or ${env:name}.
func (c *Config) Readers(name string) []string {
	seen := map[string]bool{}
	var keys []string
	add := func(key string) {
		if !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}
	every := func([]string) bool { return true }
	for _, global := range []bool{false, true} {
		for _, leaf := range credential.Leaves(c.Held(global), nil, every) {
			if c.Global(leaf.Path) == global && refers(leaf.Value, name) {
				add(leaf.Path)
			}
		}
	}
	if c.session != nil {
		for key, value := range c.session.Values {
			if refers(value, name) {
				add(key)
				continue
			}
			for _, leaf := range credential.Leaves(value, nil, every) {
				if refers(leaf.Value, name) {
					add(key + "." + leaf.Path)
				}
			}
		}
	}
	slices.Sort(keys)
	return keys
}

// refers reports whether value is a string referencing env var name.
func refers(value any, name string) bool {
	text, ok := value.(string)
	if !ok || !strings.Contains(text, "${") {
		return false
	}
	for _, raw := range reference().FindAllString(text, -1) {
		if variable := referenced(raw[2 : len(raw)-1]); variable == name || runtime.GOOS == "windows" && strings.EqualFold(variable, name) {
			return true
		}
	}
	return false
}

// Profiles returns all profile names, starting with "default" followed by sorted valid profile directories.
func (c *Config) Profiles() []string {
	names, err := c.profileNames()
	if err != nil && c.once("profiles", err.Error()) {
		log.Warn().Err(err).Msg("Failed to read profiles directory, listing only the default profile")
	}
	return names
}

// profileNames returns profile directory names and any error from reading the profiles directory.
func (c *Config) profileNames() ([]string, error) {
	names := []string{defaultProfileName}
	entries, err := os.ReadDir(filepath.Join(c.Dir(), profiles))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return names, err
	}
	for _, entry := range entries {
		if entry.IsDir() && Named(entry.Name()) && entry.Name() != defaultProfileName {
			names = append(names, entry.Name())
		}
	}
	slices.Sort(names[1:])
	return names, nil
}
