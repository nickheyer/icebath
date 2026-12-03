package speech

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
)

// Programs of yours of one kind: where their entries are kept, the placeholders a command must name and the services whose names they
// can't take
type Programs struct {
	// Section they may also sit directly under, and the table that holds them
	Section, Table string
	// Placeholders a command must name, each a set of which one will do, with what goes there
	Needs []Placeholder
	// Setting that chooses the service in use
	Choice string
	// Names of the services of the kind registered now, whether each is a program of yours; the first registered of a name wins
	names func(cfg *config.Config) map[string]bool
}

// A placeholder a command must name: one of the names will do
type Placeholder struct {
	Names []string
	// What icebath puts there, after "where"
	Holds string
}

// Programs of yours that read text aloud
func (s *Speech) SpeechPrograms() Programs {
	return Programs{Section: speechconfig.TTS, Table: speechconfig.TTSCommands, Choice: speechconfig.TTSProvider,
		Needs: []Placeholder{{Names: []string{"input_path", "text_path"}, Holds: "the file of the text to speak goes"},
			{Names: []string{"output_path"}, Holds: "the audio file it writes goes"}},
		names: func(cfg *config.Config) map[string]bool {
			out := map[string]bool{}
			for _, v := range s.Voices(cfg) {
				if _, seen := out[v.Name]; !seen {
					out[v.Name] = v.Program
				}
			}
			return out
		}}
}

// Programs of yours that turn a recording into text
func (s *Speech) RecognitionPrograms() Programs {
	return Programs{Section: speechconfig.STT, Table: speechconfig.STTCommands, Choice: speechconfig.STTProvider,
		Needs: []Placeholder{{Names: []string{"input_path"}, Holds: "the recording goes"}},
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

// Placeholder of a command: a name in braces, single or doubled, no dollar before it
func placeholder(name string) *regexp.Regexp {
	return regexp.MustCompile(`(^|[^$])\{\{?` + regexp.QuoteMeta(name) + `\}\}?`)
}

// Why a command can't run as a program of this kind, nil when it can: empty, or naming none of the names of a placeholder it needs
func (p Programs) Command(command string) error {
	command = strings.TrimSpace(command)
	if command == "" {
		return errors.New("A program needs a command.")
	}
	for _, need := range p.Needs {
		if !slices.ContainsFunc(need.Names, func(name string) bool { return placeholder(name).MatchString(command) }) {
			return fmt.Errorf("The command must name {%s}, where %s.", need.Names[0], need.Holds)
		}
	}
	return nil
}

// Why a name can't be a new program's, nil when it can: not a name a key holds, or the name of a service there is already. Old is the name
// of the program given the new one, empty for a program added, which keeps its own name in any case
func (p Programs) Name(cfg *config.Config, name, old string) error {
	switch {
	case name == "":
		return errors.New("A program needs a name.")
	case !config.Named(name) || name == "providers":
		return errors.New("A program's name holds only lower case letters, digits, - and _.")
	}
	if program, taken := p.names(cfg)[name]; taken && name != Normal(old) {
		if program {
			return fmt.Errorf("You have a program called %s already.", name)
		}
		return fmt.Errorf("%s is the name of a service of icebath. Give your program another name.", name)
	}
	return nil
}

// Why an entry can't be a program of this kind, nil when it can: its command, and each field it holds as the entry's fields take it
func (p Programs) entry(cfg *config.Config, name string, value any) error {
	entry, ok := value.(map[string]any)
	if !ok {
		return fmt.Errorf("The program %s must be a set of named values.", name)
	}
	if kind := strings.ToLower(strings.TrimSpace(cast.ToString(entry["type"]))); kind != "" && kind != "command" {
		return fmt.Errorf("The program %s can only be of the type command.", name)
	}
	if err := p.Command(cast.ToString(entry["command"])); err != nil {
		return fmt.Errorf("%s %w", "The program "+name+" can't run.", err)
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

// Programs of yours as the settings keep them after a write a person asked for of the key, as written: the whole table, one program or a
// part of one at any depth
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

// Value with the part under the path inside it made the one given, nil taking it out, the tables on the way made where it holds none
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

// Value with the part under the path inside it given the name to, as it is for a path it holds nothing under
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

// Deep copy of a value read from the settings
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

// Guard of the table of programs: a write that would keep a program that can't run is refused, whichever way it comes, and a program the
// settings rename is renamed as Rename renames it, the choice of it following
func (p Programs) Guard() config.Guard {
	return config.Guard{Check: p.check, Rename: p.renamed}
}

// Why a write a person asked for of the key can't be kept, nil when it can: a program it changes whose name can't be a program's, or that
// can't run as it then reads, its references read as the variables they name, as the program runs
func (p Programs) check(cfg *config.Config, key string, value any) error {
	table, changed := p.after(cfg, key, value)
	for _, name := range changed {
		if !config.Named(name) || name == "providers" {
			return errors.New("A program's name holds only lower case letters, digits, - and _.")
		}
		if program, taken := p.names(cfg)[name]; taken && !program {
			return fmt.Errorf("%s is the name of a service of icebath. Give your program another name.", name)
		}
		if err := p.entry(cfg, name, cfg.Expanded(table[name])); err != nil {
			return err
		}
	}
	return nil
}

// Gives what the settings keep under the key in the table the name to, as a person asks for it through the settings: a program renamed as
// Rename renames one, in place, the choice of it following; a part of a program left to the rename the settings make once the program still
// runs as it then reads; the table itself keeps its name
func (p Programs) renamed(cfg *config.Config, key, to string) (bool, error) {
	rest, ok := strings.CutPrefix(key, p.Table+".")
	if !ok {
		return false, errors.New("The table of your programs keeps its name. Rename a program in it instead.")
	}
	name, inside, part := strings.Cut(rest, ".")
	switch {
	case cfg.Stored(key) == nil:
		// Nothing to rename, which the rename the settings make leaves as it is
		return true, nil
	case !part:
		_, err := p.rename(cfg, key, name, to)
		return true, err
	}
	// The stored record keeps a command that names an unset variable, which check reads too
	entry := renamedIn(clone(cfg.Expanded(cast.ToStringMap(cfg.Stored(p.Table))[name])), strings.Split(inside, "."), to)
	return false, p.entry(cfg, name, entry)
}

// Key of a program of yours as the settings keep it, its name as the settings file spells it: under the table, or directly under the
// section when it sits there; empty for a name no program has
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

// Name of the entries that the name of a program answers to as its service is named by it, in lower case: the same name, else the first in
// order that is the same in lower case; false when none is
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

// Adds a program of yours with its command, after the checks of its name and command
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

// Changes one field of a program of yours, null putting its default back, that field alone written so the rest of the program stays as
// written; refused when the program could then not run as it reads
func (p Programs) Change(cfg *config.Config, name, field string, value any) error {
	key := p.Key(cfg, name)
	switch {
	case key == "":
		return fmt.Errorf("You have no program called %s.", name)
	case !config.Named(field):
		return fmt.Errorf("A program has no field called %q.", field)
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

// Gives a program of yours another name, the choice of it following; whether the settings chose it
func (p Programs) Rename(cfg *config.Config, name, to string) (bool, error) {
	key := p.Key(cfg, name)
	if key == "" {
		return false, fmt.Errorf("You have no program called %s.", name)
	}
	return p.rename(cfg, key, name, Normal(to))
}

// Gives the program of yours kept under the key, called name, the name to, the choice of it following; whether the settings chose it. A
// program in the table is renamed in place, keeping its place, its comments and every reference in it; one sitting directly under the
// section moves into the table under its new name as relocate moves it. Refused before anything is changed when the choice of it can't
// follow it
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

// Moves a program of yours that sits directly under the section into the table under the name to, which can't be a rename in place as it
// leaves one table for another: kept under its new name as the settings file writes it, so every reference in it stays, through the guard
// of the table, then taken from its old place. Refused before anything is written when either place is locked or the administrator pins
// anything under the old one, which would stay there; the program kept under its new name is taken out again when its old place can't be
// cleared, so the move is made whole or not at all and the program is never lost nor left in both places
func (p Programs) relocate(cfg *config.Config, key, to string) error {
	target := p.Table + "." + to
	if cfg.Stored(target) != nil {
		return fmt.Errorf("Your programs hold something called %s already, so nothing was renamed.", to)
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

// Removes a program of yours, the choice of it going back to its default; whether the settings chose it
func (p Programs) Remove(cfg *config.Config, name string) (bool, error) {
	key := p.Key(cfg, name)
	if key == "" {
		return false, fmt.Errorf("You have no program called %s.", name)
	}
	if err := cfg.Set(key, nil); err != nil {
		return false, err
	}
	if Chosen(cfg, p.Choice) != name {
		return false, nil
	}
	return true, cfg.Change(p.Choice, nil)
}
