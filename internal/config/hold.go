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

	"github.com/nickheyer/icebath/v2/internal/config/credential"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Name of the profile that is always there, the first Profiles lists
const defaultProfileName = "default"

// Where Hold keeps a key written to a setting: the variable of the .env that holds it, what the setting keeps in its place, and the
// profiles whose .env holds it
type Held struct {
	// Variable of the .env that holds the key
	Variable string
	// What the setting keeps in place of the key: ${Variable}, or nil when the setting reads Variable itself, so its copy in the file goes
	Kept any
	// Profiles whose .env holds it: the profile of the settings, or every profile for a key they share
	Profiles []string
	// What was taken out of the key as the .env keeps a credential, empty when nothing was
	Warning string
}

// Hold keeps a key written for the setting or the part under the key out of config.yaml: it saves the key, spaces around it dropped, in
// the .env of the profile, or of every profile for a key they share, and says what the setting keeps in its place, which the caller then
// writes. A whole setting that declares a variable keeps the key in its first variable and drops its copy in the file, as the variable
// decides the setting first. Any other part keeps it in the variable credential.Variable names for its key and refers to it, or, when
// another key reads that variable while it holds another key, in the first of NAME_2, NAME_3 and on that no other key reads and no .env
// holds another value in, so no key is ever written over a variable another place reads. A key the part reads already through one of its
// own variables stays in that variable, so a new key replaces the old one there. A value that holds a reference to a variable is kept as
// written and saves nothing, as a .env does not read references. Nothing is saved when the write of the setting would be refused, when a
// .env refuses the variable, or when a secret store or the administrator sets the variable over the .env: every .env written before the
// refusal is put back as it was
func (c *Config) Hold(key, value string) (Held, error) {
	own := c.Key(key)
	value = strings.TrimFunc(value, strs.Space)
	switch {
	case value == "":
		return Held{}, fmt.Errorf("There is no key in the value for %s, so nothing was saved.", own)
	case Reference(value):
		return Held{Variable: value[2 : len(value)-1], Kept: value}, nil
	case Referencing(value):
		return Held{Kept: value}, nil
	}
	if c.Ignored() {
		return Held{}, &IgnoredError{}
	}
	_, setting, whole := c.Setting(key)
	reads := whole && len(setting.Env) > 0 && EnvName(setting.Env[0])
	// The key is the credential of the part, whatever the variable it goes to is named: a masked copy of the key kept there, or in the
	// variable the setting reads, is refused, and it is cleaned as the .env keeps a credential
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
		return Held{}, fmt.Errorf("There is no key in the value for %s once the characters a key can't have are taken out, so nothing was "+
			"saved.", own)
	}
	if warning != "" {
		log.Warn().Msg(strings.TrimSpace(warning))
	}
	// The write the caller makes next is refused before any .env is written, so a refused key leaves no variable behind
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
			return Held{}, fmt.Errorf("The key was not saved, because %s is kept for every profile and the folder of the profiles can't be "+
				"read: %v.", own, err)
		}
		profiles = names
	}
	targets := make([]*Config, len(profiles))
	for i, profile := range profiles {
		targets[i] = c.In(profile)
		// The settings of this profile keep what a session laid over them, so its keys count among the readers
		if profile == c.Profile() {
			targets[i] = c
		}
	}
	held := Held{Profiles: profiles, Warning: warning}
	if reads {
		held.Variable = setting.Env[0]
		// Another profile that a variable of the setting decides for never reads the copy in the file, so its own variable is not written over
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
		// A store or the administrator that sets the variable stands over the .env, so the key saved there would never be read
		if origin := target.EnvOrigin(held.Variable); origin != "" {
			return Held{}, putBack(fmt.Errorf("%s is set by %s, which icebath reads before %s, so the key was not saved. Change %s there "+
				"instead.", held.Variable, origin, filepath.Clean(target.EnvPath()), held.Variable), held.Variable, saved)
		}
	}
	return held, nil
}

// The targets, with their profiles, that read the setting from the file: the settings the write is made through, and every other profile
// for which no variable of the setting is set, or whose .env holds the copy of the key an earlier Hold wrote there, the value the .env of
// the settings the write is made through holds, so a new key reaches every profile the old one did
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

// Whether the profile's .env holds the value given under the variable, and no store and no administrator sets the variable over it
func heldAlike(target *Config, name, value string) bool {
	held, ok := target.Dotenv()[name]
	return ok && held == value && target.EnvOrigin(name) == ""
}

// One profile's .env that Hold wrote a variable to, and what it held under that variable before
type saving struct {
	target *Config
	was    string
	had    bool
}

// The refusal of a Hold with the variable put back as it was in every .env it was written to, the latest first, and each .env that could
// not be put back said beside the refusal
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

// Variable the key written for the part under own is kept in, as Hold picks it: the one of the part's own names it reads already, else the
// name credential.Variable gives it, else the first of that name with _2, _3 and on after it that every profile it is written for can take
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

// Whether the variable is one of the names a part whose variable credential.Variable names as name may be kept in: that name, or that
// name with _2, _3 or a later number after it
func ownVariable(name, variable string) bool {
	if variable == name {
		return true
	}
	number, ok := strings.CutPrefix(variable, name+"_")
	n, err := strconv.Atoi(number)
	return ok && err == nil && n >= 2 && strconv.Itoa(n) == number
}

// Whether the variable can keep the value written for the part under own in the .env of every one of the targets: no store and no
// administrator sets it over the .env, and no other key reads it while it holds another value. A fresh name, one past the name the part
// derives, must be read by no other key at all, and held by no .env for anything but this part's own reading of it or the value itself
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

// Readers returns every key whose value as the settings keep it refers to the variable as ${name} or ${env:name}, sorted: the keys of the
// profile's own file and of the file every profile shares, each only from the file that decides it, those of the entries of a table among
// them, and the keys a session lays over the settings. On Windows, where variables are named in any case, a reference in another case
// counts too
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

// Whether the value is text that holds a reference to the variable
func refers(value any, name string) bool {
	text, ok := value.(string)
	if !ok || !strings.Contains(text, "${") {
		return false
	}
	for _, raw := range reference.FindAllString(text, -1) {
		if variable := referenced(raw[2 : len(raw)-1]); variable == name || runtime.GOOS == "windows" && strings.EqualFold(variable, name) {
			return true
		}
	}
	return false
}

// Profiles returns every profile the settings know, by name: the default one first, then every folder of the profiles whose name Named
// takes, sorted. Only the default one when the folder of the profiles can't be read, which is told once
func (c *Config) Profiles() []string {
	names, err := c.profileNames()
	if err != nil && c.once("profiles", err.Error()) {
		log.Warn().Err(err).Msg("The folder of the profiles could not be read, so only the default profile is listed")
	}
	return names
}

// Every profile the settings know, as Profiles lists them, with the error of a folder of the profiles that can't be read, when only the
// default one is listed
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
