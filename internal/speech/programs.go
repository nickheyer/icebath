package speech

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
)

// Programs defines validation and config management rules for user-configured speech CLI programs.
type Programs struct {
	// Section (legacy top-level location) and Table (current providers map) holding program entries.
	Section, Table string
	// Placeholders required in each program command template.
	Needs []Placeholder
	// Setting key selecting the active provider.
	Choice string
	// Returns all currently registered provider names mapped to whether each is a user program.
	names func(cfg *config.Config) map[string]bool
}

// Placeholder defines a required command template placeholder and its description.
type Placeholder struct {
	Names []string
	// Human-readable description appended to "for " in validation errors.
	Holds string
}

// SpeechPrograms returns Programs rules for user-configured TTS commands.
func (s *Speech) SpeechPrograms() Programs {
	return Programs{Section: speechconfig.TTS, Table: speechconfig.TTSCommands, Choice: speechconfig.TTSProvider,
		Needs: []Placeholder{{Names: []string{"input_path", "text_path"}, Holds: "the input text file"},
			{Names: []string{"output_path"}, Holds: "the output audio file"}},
		names: func(cfg *config.Config) map[string]bool {
			out := map[string]bool{None: false, speechconfig.AutoVoice: false}
			for _, v := range s.Voices(cfg) {
				if _, seen := out[v.Name]; !seen {
					out[v.Name] = v.Program
				}
			}
			return out
		}}
}

// RecognitionPrograms returns Programs rules for user-configured STT commands.
func (s *Speech) RecognitionPrograms() Programs {
	return Programs{Section: speechconfig.STT, Table: speechconfig.STTCommands, Choice: speechconfig.STTProvider,
		Needs: []Placeholder{{Names: []string{"input_path"}, Holds: "the input recording"}},
		names: func(cfg *config.Config) map[string]bool {
			out := map[string]bool{None: false, speechconfig.AutoRecognizer: false}
			for _, r := range s.Recognizers(cfg) {
				if _, seen := out[r.Name]; !seen {
					out[r.Name] = r.Program
				}
			}
			return out
		}}
}

// placeholder matches {name} or {{name}} template tokens not preceded by $.
func placeholder(name string) *regexp.Regexp {
	return regexp.MustCompile(`(^|[^$])\{\{?` + regexp.QuoteMeta(name) + `\}\}?`)
}

// Command validates that command is non-empty and includes every required placeholder.
func (p Programs) Command(command string) error {
	command = strings.TrimSpace(command)
	if command == "" {
		return errors.New("Program command is required.")
	}
	for _, need := range p.Needs {
		if !slices.ContainsFunc(need.Names, func(name string) bool { return placeholder(name).MatchString(command) }) {
			return fmt.Errorf("Command must include {%s} for %s.", need.Names[0], need.Holds)
		}
	}
	return nil
}

// Name validates a program name against naming rules and existing services (allowing old when renaming).
func (p Programs) Name(cfg *config.Config, name, old string) error {
	switch {
	case name == "":
		return errors.New("Program name is required.")
	case !config.Named(name) || name == "providers":
		return errors.New("Program name may only contain lowercase letters, digits, - and _.")
	}
	if program, taken := p.names(cfg)[name]; taken && name != Normal(old) {
		if program {
			return fmt.Errorf("A program named %s already exists.", name)
		}
		return fmt.Errorf("%s is a built-in icebath service name. Choose another name.", name)
	}
	return nil
}

// entry validates a program configuration object and its typed fields.
func (p Programs) entry(cfg *config.Config, name string, value any) error {
	entry, ok := value.(map[string]any)
	if !ok {
		return fmt.Errorf("Program %s must be an object of named fields.", name)
	}
	if kind := strings.ToLower(strings.TrimSpace(cast.ToString(entry["type"]))); kind != "" && kind != "command" {
		return fmt.Errorf("Program %s must have type \"command\".", name)
	}
	if err := p.Command(cast.ToString(entry["command"])); err != nil {
		return fmt.Errorf("Program %s is invalid: %w", name, err)
	}
	_, table, _ := cfg.Setting(p.Table)
	if table.Entry == nil {
		return nil
	}
	for _, field := range table.Entry.Fields {
		if held, ok := entry[field.Key]; ok && held != nil {
			if _, err := field.Check(held); err != nil {
				return err
			}
		}
	}
	return nil
}

// after computes the updated programs table after applying a config write to key, returning modified program names.
func (p Programs) after(cfg *config.Config, key string, value any) (map[string]any, []string) {
	table := map[string]any{}
	for name, entry := range cast.ToStringMap(cfg.Stored(p.Table)) {
		table[name] = clone(entry)
	}
	rest, _ := strings.CutPrefix(key, p.Table)
	parts := strings.Split(strings.TrimPrefix(rest, "."), ".")
	switch {
	case rest == "":
		table = map[string]any{}
		for name, entry := range cast.ToStringMap(value) {
			table[name] = entry
		}
		return table, slices.Collect(maps.Keys(table))
	case len(parts) == 1:
		if value == nil {
			delete(table, parts[0])
			return table, nil
		}
		table[parts[0]] = value
	default:
		table[parts[0]] = placed(table[parts[0]], parts[1:], value)
	}
	return table, []string{parts[0]}
}

// placed sets or deletes the nested value at path within value, creating intermediate maps as needed.
func placed(value any, path []string, part any) any {
	table, _ := value.(map[string]any)
	if table == nil {
		table = map[string]any{}
	}
	switch {
	case len(path) > 1:
		table[path[0]] = placed(table[path[0]], path[1:], part)
	case part == nil:
		delete(table, path[0])
	default:
		table[path[0]] = part
	}
	return table
}

// renamedIn renames the key at path inside value to to, returning value unchanged if absent.
func renamedIn(value any, path []string, to string) any {
	table, ok := value.(map[string]any)
	if !ok {
		return value
	}
	held, there := table[path[0]]
	switch {
	case !there:
	case len(path) > 1:
		table[path[0]] = renamedIn(held, path[1:], to)
	default:
		delete(table, path[0])
		table[to] = held
	}
	return table
}

// clone deep-copies nested maps and slices decoded from config settings.
func clone(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, inner := range v {
			out[key] = clone(inner)
		}
		return out
	case []any:
		return slices.Clone(v)
	}
	return value
}

// Guard returns a config.Guard that validates program entries and handles renames while updating Choice.
func (p Programs) Guard() config.Guard {
	return config.Guard{Check: p.check, Rename: p.renamed}
}

// check validates proposed changes to the programs table with environment references expanded.
func (p Programs) check(cfg *config.Config, key string, value any) error {
	table, changed := p.after(cfg, key, value)
	for _, name := range changed {
		if !config.Named(name) || name == "providers" {
			return errors.New("Program name may only contain lowercase letters, digits, - and _.")
		}
		if program, taken := p.names(cfg)[name]; taken && !program {
			return fmt.Errorf("%s is a built-in icebath service name. Choose another name.", name)
		}
		if err := p.entry(cfg, name, cfg.Expanded(table[name])); err != nil {
			return err
		}
	}
	return nil
}

// renamed handles config.Rename calls inside the programs table, validating field renames and migrating Choice on program renames.
func (p Programs) renamed(cfg *config.Config, key, to string) (bool, error) {
	rest, ok := strings.CutPrefix(key, p.Table+".")
	if !ok {
		return false, errors.New("The providers table cannot be renamed. Rename a program inside it instead.")
	}
	name, inside, part := strings.Cut(rest, ".")
	switch {
	case cfg.Stored(key) == nil:
		// Missing keys require no changes.
		return true, nil
	case !part:
		_, err := p.rename(cfg, key, name, to)
		return true, err
	}
	// Expand stored env vars so validation sees the effective command.
	entry := renamedIn(clone(cfg.Expanded(cast.ToStringMap(cfg.Stored(p.Table))[name])), strings.Split(inside, "."), to)
	return false, p.entry(cfg, name, entry)
}

// Key returns the stored config key for program name (in Table or directly under Section), or empty if not found.
func (p Programs) Key(cfg *config.Config, name string) string {
	if held, ok := heldName(cast.ToStringMap(cfg.Stored(p.Table)), name); ok {
		return p.Table + "." + held
	}
	section := cast.ToStringMap(cfg.Stored(p.Section))
	if held, ok := heldName(section, name); ok {
		if _, program := section[held].(map[string]any); program && strings.TrimSpace(cfg.GetString(p.Section+"."+held+".command")) != "" {
			return p.Section + "." + held
		}
	}
	return ""
}

// heldName finds the map key matching name (exact match first, then case-insensitive sorted match).
func heldName(entries map[string]any, name string) (string, bool) {
	if _, ok := entries[name]; ok {
		return name, true
	}
	for _, held := range slices.Sorted(maps.Keys(entries)) {
		if Normal(held) == Normal(name) {
			return held, true
		}
	}
	return "", false
}

// Add registers a new program after validating its name and command.
func (p Programs) Add(cfg *config.Config, name, command string) error {
	name = Normal(name)
	if err := p.Name(cfg, name, ""); err != nil {
		return err
	}
	if err := p.Command(command); err != nil {
		return err
	}
	return cfg.Change(p.Table+"."+name, map[string]any{"command": strings.TrimSpace(command)})
}

// Change updates a single field of an existing program (or resets it when nil), rejecting invalid configurations.
func (p Programs) Change(cfg *config.Config, name, field string, value any) error {
	key := p.Key(cfg, name)
	switch {
	case key == "":
		return fmt.Errorf("No program named %s exists.", name)
	case !config.Named(field):
		return fmt.Errorf("Program has no field named %q.", field)
	}
	if !strings.HasPrefix(key, p.Table+".") {
		entry := placed(clone(cfg.Get(key)), []string{field}, cfg.Expanded(value))
		if err := p.entry(cfg, name, entry); err != nil {
			return err
		}
		return cfg.Set(key+"."+field, value)
	}
	return cfg.Change(key+"."+field, value)
}

// Rename renames a program and updates Choice if it was selected, returning whether Choice pointed to it.
func (p Programs) Rename(cfg *config.Config, name, to string) (bool, error) {
	key := p.Key(cfg, name)
	if key == "" {
		return false, fmt.Errorf("No program named %s exists.", name)
	}
	return p.rename(cfg, key, name, Normal(to))
}

// rename moves or renames the program at key to to and updates Choice if selected.
// Programs in Table are renamed in place; top-level Section entries are relocated into Table atomically.
func (p Programs) rename(cfg *config.Config, key, name, to string) (bool, error) {
	chosen := Chosen(cfg, p.Choice) == Normal(name)
	if to == name {
		return chosen, nil
	}
	if err := p.Name(cfg, to, name); err != nil {
		return false, err
	}
	if chosen {
		if locked := cfg.Lock(p.Choice); locked != nil {
			return false, locked
		}
	}
	if strings.HasPrefix(key, p.Table+".") {
		if err := cfg.Move(key, to); err != nil {
			return false, err
		}
	} else if err := p.relocate(cfg, key, to); err != nil {
		return false, err
	}
	if !chosen {
		return false, nil
	}
	return true, cfg.Change(p.Choice, to)
}

// relocate moves a top-level Section program into Table under to, rolling back if clearing the old key fails.
func (p Programs) relocate(cfg *config.Config, key, to string) error {
	target := p.Table + "." + to
	if cfg.Stored(target) != nil {
		return fmt.Errorf("A provider entry named %s already exists; rename aborted.", to)
	}
	for _, each := range []string{key, target} {
		if locked := cfg.Lock(each); locked != nil {
			return locked
		}
	}
	for _, pinned := range cfg.ManagedKeys() {
		if strings.HasPrefix(pinned, key+".") {
			if locked := cfg.Lock(pinned); locked != nil {
				return locked
			}
		}
	}
	if err := cfg.Writable(key); err != nil {
		return err
	}
	if err := cfg.Change(target, cfg.Stored(key)); err != nil {
		return err
	}
	if err := cfg.Set(key, nil); err != nil {
		if undone := cfg.Set(target, nil); undone != nil {
			return errors.Join(err, undone)
		}
		return err
	}
	return nil
}

// Remove deletes a program and resets Choice to default if it was selected, returning whether Choice pointed to it.
func (p Programs) Remove(cfg *config.Config, name string) (bool, error) {
	key := p.Key(cfg, name)
	if key == "" {
		return false, fmt.Errorf("No program named %s exists.", name)
	}
	if err := cfg.Set(key, nil); err != nil {
		return false, err
	}
	if Chosen(cfg, p.Choice) != name {
		return false, nil
	}
	return true, cfg.Change(p.Choice, nil)
}
