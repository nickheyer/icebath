package doctor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct{}

// Registers the checks of the settings: the config files, the keys they hold and the .env of the profile
func Register(host *doctor.Doctor) {
	host.Register(checks{})
}

func (checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "config.backend", Title: "Where settings are kept", Area: doctor.AreaSettings, Order: 10, Run: backend},
		{Name: "config.files", Title: "Config files", Area: doctor.AreaSettings, Order: 20, Run: files},
		{Name: "config.keys", Title: "Settings", Area: doctor.AreaSettings, Order: 30, Run: keys},
		{Name: "config.variables", Title: "Settings variables", Area: doctor.AreaSettings, Order: 35, Run: variables},
		{Name: "config.env", Title: "Keys file", Area: doctor.AreaSettings, Order: 40, Run: env},
		{Name: "config.pins", Title: "Administrator's settings", Area: doctor.AreaSettings, Order: 50, Run: pins},
		{Name: "config.shadowed", Title: "Settings that don't take", Area: doctor.AreaSettings, Order: 60, Run: shadowed},
	}
}

// Whether the settings of the profile can be read where they are kept: the backend the variable names, and Remote Config when it is
// that, with the administrator's config.yaml it leaves out, and whether this run leaves the settings files out
func backend(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	name, err := cfg.Backend()
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The settings backend variable has an unknown value",
			Detail: doctor.Said(err), Fix: "Set " + config.BackendEnv + " to file or remote, or take it out of the environment.", Key: "variable"}}, nil
	}
	var out []doctor.Finding
	if cfg.Ignored() {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "This run leaves your settings files out", Detail: config.IgnoreEnv,
			Fix: "Start icebath without " + config.IgnoreEnv + " set to use your settings files and let the doctor repair them.", Key: "ignored"})
	}
	if name != "remote" {
		return out, nil
	}
	if err := cfg.Usable(cfg.Profile()); err != nil {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Remote Config can't serve this profile's settings", Detail: doctor.Said(err),
			Fix: "Check the Remote Config address and credentials in the environment, and that the service responds.", Key: "remote"})
	} else {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "The settings come from Remote Config", Detail: cfg.RemoteState()})
	}
	if path := cfg.IgnoredPins(); path != "" {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The administrator's config.yaml has no effect", Detail: path,
			Fix: fmt.Sprintf("Remove %s. While %s is remote, settings and locks come only from the remote settings.", path, config.BackendEnv),
			Key: "ignored-pins"})
	}
	return out, nil
}

// A config file of one scope, as the checks name it
type scope struct {
	path   string
	global bool
	title  string
}

// The config files of the profile: the one every profile shares, and its own when its settings are kept in a file
func scopes(cfg *config.Config) []scope {
	shared, own := cfg.Files()
	out := []scope{{path: shared, global: true, title: "The config.yaml every profile shares"}}
	if own != "" {
		out = append(out, scope{path: own, title: "The config.yaml for profile " + cfg.Profile()})
	}
	return out
}

// Whether each config file reads and parses. One that does not is repaired with the newest copy of it that did, the broken one kept
func files(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, file := range scopes(cfg) {
		data, err := os.ReadFile(file.path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			fix := "Run the Config files check in /doctor again in a moment, as a read can fail while another program holds the file."
			if errors.Is(err, fs.ErrPermission) {
				fix = "Give the user icebath runs as the right to read and write " + file.path + "."
			}
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: file.title + " can't be read", Detail: doctor.Said(err),
				Fix: fix + meanwhile(cfg, file.global), Key: "unreadable:" + file.path})
			continue
		}
		problem := config.Problem(data)
		if problem == nil {
			continue
		}
		finding := doctor.Finding{Status: doctor.Fail, Text: file.title + " does not parse", Detail: doctor.Said(problem),
			Fix: "Open " + file.path + " in Settings files in /settings and fix it, then run the Config files check in /doctor again." +
				meanwhile(cfg, file.global), Key: "broken:" + file.path}
		if good := goodCopy(file.path); good != "" {
			path := file.path
			finding.Fix = "Fix " + path + " in Settings files in /settings, or let the doctor put back the last copy that parsed." +
				meanwhile(cfg, file.global)
			finding.Repair = func(context.Context) (string, error) { return restore(cfg, path, good) }
		}
		out = append(out, finding)
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "The config files read and parse"})
	}
	return out, nil
}

// What icebath runs on until the config file of the scope reads and parses again, said after a fix, empty while it serves its own settings
func meanwhile(cfg *config.Config, global bool) string {
	failed, ok := errors.AsType[*config.ReadError](cfg.Failed(global))
	if !ok {
		return ""
	}
	switch failed.Fallback {
	case config.LastGood:
		return " Until then icebath uses the settings it had before the edit."
	case config.GoodCopy:
		return " Until then icebath uses the last settings that worked."
	}
	return " Until then icebath uses the default settings."
}

// Newest copy of a config file that parses, empty when there is none
func goodCopy(path string) string {
	for _, copied := range config.Backups(path, config.Good) {
		if data, err := os.ReadFile(copied); err == nil && config.Problem(data) == nil {
			return copied
		}
	}
	return ""
}

// Puts the good copy in place of the broken file, keeping a copy of the broken one for the user to compare. The file keeps its mode as
// every write of the settings keeps it: without the bits for others, unless something else decides the modes of the install
func restore(cfg *config.Config, path, good string) (string, error) {
	data, err := os.ReadFile(good)
	if err != nil {
		return "", err
	}
	kept := config.Backup(path, config.Corrupt, config.BackupKeep)
	if err := fsx.Keep(path, data, 0o600, profile.Settled(cfg).Kept != ""); err != nil {
		return "", err
	}
	said := "Put back " + filepath.Base(good) + " as " + path
	if kept != "" {
		said += ", the broken file kept as " + kept
	}
	return said, nil
}

// keys reports config file keys that are not settings, keys in the wrong file, and values that do not read as they are written, each entry
// of a table whose entries are known things, one value or named fields among them. The repairs remove a key that is not a setting, move a
// key to the right file, write a list or a table written as one text as one, keep the items a list reads, and put back the default of a
// value nothing reads
func keys(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, file := range scopes(cfg) {
		// A file that does not read or parse is served from a fallback, which is not what it holds, and refuses every repair
		if _, broken := errors.AsType[*config.ReadError](cfg.Failed(file.global)); broken {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: file.title + " is not checked until it reads and parses",
				Fix: "Fix it as the Config files check in /doctor says, then run this check again.", Key: "unchecked:" + file.path})
			continue
		}
		j := judge{cfg: cfg, file: &file}
		walk(cfg, cfg.Held(file.global), "", func(key string, value any) {
			out = append(out, j.key(key, value)...)
		})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Every config file key is a valid setting with a valid value"})
	}
	return out, nil
}

// Calls see on every key of the tree that is a setting, inside a table setting, or no setting at all, going into the sections it names
func walk(cfg *config.Config, tree map[string]any, prefix string, see func(key string, value any)) {
	names := make([]string, 0, len(tree))
	for name := range tree {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		key, value := prefix+name, tree[name]
		if _, _, ok := cfg.Setting(key); ok {
			see(key, value)
			continue
		}
		if _, _, ok := cfg.Under(key); ok {
			continue
		}
		if child, mapping := value.(map[string]any); mapping {
			if _, ok := cfg.Section(key); ok {
				walk(cfg, child, key+".", see)
				continue
			}
		}
		see(key, value)
	}
}

// How the values of one place are judged: as a config file of the profile holds them, which the repairs change, or as the administrator
// pins them, which only fix says how to change
type judge struct {
	cfg *config.Config
	// File the values are kept in, nil for the values the administrator pins or a system declares
	file *scope
	// What to do about the pinned value under a key, for the pins
	fix func(key string) string
}

// Repair of a value nothing reads, and what a fix offers it as after "let the doctor"
type reset struct {
	offer string
	run   func(context.Context) (string, error)
}

// What is wrong with one key of a file, nothing for a setting in its own file that reads as it is written
func (j judge) key(key string, value any) []doctor.Finding {
	cfg, file := j.cfg, j.file
	name, ref := "The config.yaml for profile "+cfg.Profile(), key+"@profile"
	if file.global {
		name, ref = "The shared config.yaml", key+"@shared"
	}
	_, setting, known := cfg.Setting(key)
	switch {
	case !known:
		return []doctor.Finding{{Status: doctor.Warn, Text: name + " contains " + key + ", which is not a setting", Key: "stray:" + ref,
			Fix: "Take " + key + " out of " + file.path + ", or correct its name. /settings lists every setting.",
			Repair: func(context.Context) (string, error) {
				return "Took " + key + " out of " + file.path, cfg.Drop(file.global, key)
			}}}
	case cfg.Global(key) != file.global:
		where := "each profile's config.yaml"
		if cfg.Global(key) {
			where = "the config.yaml every profile shares"
		}
		return []doctor.Finding{{Status: doctor.Warn, Text: name + " contains " + key + ", which is only read from " + where,
			Key: "misplaced:" + ref, Fix: "Move " + key + " from " + file.path + " to " + where + ".",
			Repair: func(context.Context) (string, error) {
				if !cfg.Holds(key) {
					if err := cfg.Set(key, value); err != nil {
						return "", err
					}
				}
				return "Moved " + key + " to " + where, cfg.Drop(file.global, key)
			}}}
	}
	return j.value(setting, key, setting.Title, place(setting), value, j.restoring(key))
}

// What is wrong with one value written for a setting, or for a field of an entry of a table, judged first as the reader reads it and then
// by the setting and the owner of its key. where is where a person changes it by hand, reset the repair of a value nothing reads
func (j judge) value(setting config.Setting, key, label, where string, value any, reset reset) []doctor.Finding {
	// A table whose entries are judged field by field says a reference that stands for nothing at the field that holds it
	if j.file != nil && !fielded(setting) {
		if unset := j.cfg.Unset(setting, value); unset != "" {
			return []doctor.Finding{j.finding(doctor.Warn, label+" refers to a variable that is not set", key+": "+unset, "unset",
				"Set the variable, or change "+key+" in "+where+".", key, nil)}
		}
	}
	taken, set, whole := setting.Taken(j.read(value))
	text, isText := value.(string)
	structured := isText && structuredFor(setting.Kind(), text)
	switch {
	case set && whole:
		checked, _ := setting.Check(taken)
		if err := j.cfg.Refused(key, checked); err != nil {
			return []doctor.Finding{j.refused(label, key, where, err, reset)}
		}
		if structured {
			return j.written(setting, key, label, text)
		}
		if table, ok := value.(map[string]any); ok && setting.Kind() == config.Table {
			return j.entries(setting, key, table)
		}
		return nil
	case set && setting.Kind() == config.List:
		if found := j.partial(setting, key, label, where, value); found != nil {
			return found
		}
	case !set && structured:
		if found := j.quoted(setting, key, label, where, text, reset); found != nil {
			return found
		}
	}
	if err := j.unread(setting, key, value); err != nil {
		return []doctor.Finding{j.refused(label, key, where, err, reset)}
	}
	return nil
}

// Value as the reader reads it: with the variables its references name put in for a file, as written for a pin, whose references nothing
// reads
func (j judge) read(value any) any {
	if j.file == nil {
		return value
	}
	return j.cfg.Expanded(value)
}

// Why a value the reader reads nothing of, or not all of, can't be read: what the setting says of it, the path it names, a reference a pin
// holds, or the owner of its key. nil for a value that only writes nothing, such as blank text where blank is no value
func (j judge) unread(setting config.Setting, key string, value any) error {
	if text, ok := value.(string); ok && setting.Kind() == config.List {
		if items, listed := setting.Listed(text); listed {
			value = items
		}
	}
	checked, err := setting.Check(value)
	if err != nil {
		return err
	}
	if _, err := setting.Located(checked); err != nil {
		return err
	}
	if text, ok := value.(string); ok && j.file == nil && config.Referencing(text) && setting.Supplies == nil {
		return fmt.Errorf("A pinned value is read as it is written, so %s stands for nothing.", text)
	}
	read := j.read(value)
	if guarded, err := setting.Check(read); err == nil {
		read = guarded
	}
	return j.cfg.Refused(key, read)
}

// A list or a table written as one text that starts as JSON does, which the reader reads whole: a note, as it works, with a repair that
// writes the list or the table in its place, every reference in it kept as written. Nothing for a pin
func (j judge) written(setting config.Setting, key, label, text string) []doctor.Finding {
	if j.file == nil {
		return nil
	}
	var value any
	switch setting.Kind() {
	case config.List:
		items, ok := setting.Listed(text)
		if !ok {
			return nil
		}
		checked, err := setting.Check(items)
		if err != nil {
			return nil
		}
		value = checked
	case config.Table:
		var named map[string]any
		if json.Unmarshal([]byte(strings.TrimSpace(text)), &named) != nil {
			return nil
		}
		value = named
	default:
		return nil
	}
	what, size := container(setting), count(setting, value)
	return []doctor.Finding{j.finding(doctor.Note, label+" is written as one text, which icebath reads as "+size, key, "text",
		"Write it as a "+what+" in "+j.path()+", or let the doctor write it so.", key, j.writing(key, value, "as a "+what+" of "+size))}
}

// Text that starts as a JSON list or table does but is none, which the reader reads as no list and no table, though YAML reads it as one:
// a warning with a repair that writes what YAML reads in its place, the items the setting takes kept. nil when YAML reads no such list or
// table from it, or nothing in it the setting takes
func (j judge) quoted(setting config.Setting, key, label, where, text string, reset reset) []doctor.Finding {
	var parsed any
	if yaml.Unmarshal([]byte(text), &parsed) != nil {
		return nil
	}
	// What the repair writes, every reference kept as written, and what the owner of the key judges, as the reader reads it
	var value, read any
	switch held := parsed.(type) {
	case []any:
		if setting.Kind() != config.List {
			return nil
		}
		kept, _ := j.kept(setting, held)
		if len(kept) == 0 {
			return nil
		}
		checked, err := setting.Check(kept)
		if err != nil {
			return nil
		}
		value, read = checked, checked
		if guarded, err := setting.Check(j.read(kept)); err == nil {
			read = guarded
		}
	case map[string]any:
		if setting.Kind() != config.Table {
			return nil
		}
		if _, err := setting.Check(held); err != nil {
			return nil
		}
		value, read = held, j.read(held)
	default:
		return nil
	}
	if err := j.cfg.Refused(key, read); err != nil {
		return []doctor.Finding{j.refused(label, key, where, err, reset)}
	}
	detail := key
	if !secret(setting, parsed) {
		detail += ": '" + strs.Line(text) + "'"
	}
	what := container(setting)
	return []doctor.Finding{j.finding(doctor.Warn, label+" is written as text icebath can't read as a "+what+", so the default applies", detail,
		"quoted", "Write it as a "+what+" in "+j.path()+", or let the doctor write it so.", key,
		j.writing(key, value, "as a "+what+" of "+count(setting, value)))}
}

// A list the reader reads only some items of: the items it leaves out said, and a repair that writes the items it reads, every reference
// kept as written. nil when it reads none of them, which leaves the list to its default
func (j judge) partial(setting config.Setting, key, label, where string, value any) []doctor.Finding {
	items, ok := value.([]any)
	if text, isText := value.(string); isText {
		items, ok = setting.Listed(text)
	}
	if !ok {
		return nil
	}
	kept, left := j.kept(setting, items)
	if len(kept) == 0 {
		return nil
	}
	checked, err := setting.Check(kept)
	if err != nil {
		return nil
	}
	detail := key
	if _, err := setting.Check(items); err != nil {
		detail += ": " + doctor.Said(err)
	} else if !setting.Secret {
		words := make([]string, len(left))
		for i, item := range left {
			words[i] = fmt.Sprint(item)
		}
		detail += ": it does not take " + strs.And(words)
	}
	return []doctor.Finding{j.finding(doctor.Warn, label+" holds items it does not take", detail, "items",
		"Change "+key+" in "+where+", or let the doctor take out the items it does not take.", key,
		j.writing(key, checked, "with the "+count(setting, checked)+" it takes"))}
}

// Items of a list the setting reads, each judged on its own as the reader judges it, the first of two equal ones kept, and the items it
// leaves out
func (j judge) kept(setting config.Setting, items []any) (kept, left []any) {
	for _, item := range items {
		_, set, whole := setting.Taken([]any{j.read(item)})
		switch {
		case !set || !whole:
			left = append(left, item)
		case !slices.ContainsFunc(kept, func(have any) bool { return config.Equal(have, item) }):
			kept = append(kept, item)
		}
	}
	return kept, left
}

// A value the setting or the owner of its key refuses, which the reader does not read as written
func (j judge) refused(label, key, where string, err error, reset reset) doctor.Finding {
	return j.finding(doctor.Warn, label+" holds a value it does not take", key+": "+doctor.Said(err), "refused",
		"Change "+key+" in "+where+", or let the doctor "+reset.offer+".", key, reset.run)
}

// Each entry of a table whose entries are known things, one value or named fields: a name none of the things has, which nothing reads, an
// entry that is no set of named values while its fields are named, which reads as empty, and each declared field judged as the field it is
func (j judge) entries(table config.Setting, key string, held map[string]any) []doctor.Finding {
	if !byEntry(table) {
		return nil
	}
	entry := table.Entry
	var names []config.Option
	if entry.Names != nil {
		names = entry.Names()
	}
	var out []doctor.Finding
	for _, name := range slices.Sorted(maps.Keys(held)) {
		at, value := key+"."+config.Escape(name), held[name]
		switch {
		case entry.Names != nil && !listed(names, name, entry.IgnoreCase):
			out = append(out, j.unknown(table, at, name, names))
		case oneValue(entry):
			field, ok := table.Part(config.Escape(name))
			if !ok {
				continue
			}
			if field.Supplies == nil {
				field.Supplies = table.Supplies
			}
			out = append(out, j.value(field, at, field.Title+" for the "+noun(table)+" "+name, place(table), value, j.removing(at))...)
		case table.Things():
			out = append(out, j.fields(table, at, name, "", entry, value)...)
		}
	}
	return out
}

// The fields one entry of named fields holds, or a group of its fields, each judged as the field it is. A value that is no set of named
// values reads as an empty entry
func (j judge) fields(table config.Setting, at, name, group string, entry *config.Entry, value any) []doctor.Finding {
	if value == nil {
		return nil
	}
	held, ok := value.(map[string]any)
	if !ok {
		return []doctor.Finding{j.shapeless(table, at, name, group, entry, value)}
	}
	var out []doctor.Finding
	for _, part := range slices.Sorted(maps.Keys(held)) {
		declared, isGroup, ok := entry.Declared(part)
		if !ok {
			continue
		}
		fieldAt := at + "." + config.Escape(part)
		if isGroup {
			out = append(out, j.fields(table, fieldAt, name, group+part+".", declared.Entry, held[part])...)
			continue
		}
		field, ok := table.EntryField(config.Escape(name) + "." + group + part)
		if !ok {
			continue
		}
		if field.Supplies == nil {
			field.Supplies = table.Supplies
		}
		out = append(out, j.value(field, fieldAt, field.Title+" for the "+noun(table)+" "+name, place(table), held[part],
			j.defaulting(fieldAt, field, held))...)
	}
	return out
}

// An entry, or a group of an entry's fields, that is no set of named values while its fields are named. Text that holds one as JSON or
// YAML writes it is written as one by the repair, anything else is taken out
func (j judge) shapeless(table config.Setting, at, name, group string, entry *config.Entry, value any) doctor.Finding {
	subject := "The " + noun(table) + " " + name + " in " + table.Title
	if group != "" {
		subject = "The " + strings.TrimSuffix(group, ".") + " fields of the " + noun(table) + " " + name
	}
	detail := at + ": it is a set of " + strs.And(fieldNames(entry)) + "."
	if text, ok := value.(string); ok && structuredFor(config.Table, text) {
		var parsed any
		if yaml.Unmarshal([]byte(text), &parsed) == nil {
			if named, isTable := parsed.(map[string]any); isTable {
				return j.finding(doctor.Warn, subject+" is written as one text rather than as a set of named values", detail, "text",
					"Write it as a set of named values in "+j.path()+", or let the doctor write it so.", at,
					j.writing(at, named, "as a set of named values"))
			}
		}
	}
	return j.finding(doctor.Warn, subject+" is "+kindOf(value)+", so it reads as empty", detail, "shape",
		"Write it as a set of named values in "+j.path()+", or let the doctor take it out.", at, j.removing(at).run)
}

// An entry under a name none of the known things of the table has, which nothing reads: said with the nearest name, and taken out by the
// repair
func (j judge) unknown(table config.Setting, at, name string, names []config.Option) doctor.Finding {
	values := make([]string, len(names))
	for i, option := range names {
		values[i] = option.Value
	}
	nouns := strs.Plural(noun(table))
	detail := at
	if len(values) > 0 {
		detail += ": the " + nouns + " are " + strs.And(values) + "."
	}
	fix := "Rename it to one of the " + nouns + " in " + j.path() + ", or let the doctor take it out."
	if near := nearest(name, values); near != "" {
		fix = "Rename it to " + near + " in " + j.path() + " if that is the " + noun(table) + " you meant, or let the doctor take it out."
	}
	return j.finding(doctor.Warn, table.Title+" holds "+name+", which is not one of the "+nouns+", so nothing reads it", detail, "entry", fix,
		at, j.removing(at).run)
}

// Finding about the value under a key: with the fix and the repair of a file, with what the administrator does about it and no repair for
// a pin
func (j judge) finding(status doctor.Status, text, detail, name, fix, key string, repair func(context.Context) (string, error)) doctor.Finding {
	finding := doctor.Finding{Status: status, Text: text, Detail: detail, Key: name + ":" + j.ref(key)}
	if j.file == nil {
		finding.Fix = j.fix(key)
		return finding
	}
	finding.Fix, finding.Repair = fix, repair
	return finding
}

// Name of a finding about the key within its check: the key with the file it is in, the key alone for a pin
func (j judge) ref(key string) string {
	switch {
	case j.file == nil:
		return key
	case j.file.global:
		return key + "@shared"
	}
	return key + "@profile"
}

// Path of the file the values are kept in, empty for the pins
func (j judge) path() string {
	if j.file == nil {
		return ""
	}
	return j.file.path
}

// Repair that puts the default of a setting back by taking its key out of the file
func (j judge) restoring(key string) reset {
	if j.file == nil {
		return reset{}
	}
	cfg, global := j.cfg, j.file.global
	return reset{offer: "put its default back", run: func(context.Context) (string, error) {
		if err := cfg.Drop(global, key); err != nil {
			return "", err
		}
		return "Restored the default for " + key, nil
	}}
}

// Repair that takes the key out of the file through the owner of the key
func (j judge) removing(key string) reset {
	if j.file == nil {
		return reset{}
	}
	cfg, path := j.cfg, j.file.path
	return reset{offer: "take it out", run: func(context.Context) (string, error) {
		if err := cfg.Change(key, nil); err != nil {
			return "", err
		}
		return "Took " + key + " out of " + path, nil
	}}
}

// Repair that puts the default of a field of an entry back: the field taken out of the file, or written as its default where it is all
// its entry holds, so the entry stays
func (j judge) defaulting(key string, field config.Setting, entry map[string]any) reset {
	if j.file == nil {
		return reset{}
	}
	cfg, global, alone := j.cfg, j.file.global, len(entry) == 1
	return reset{offer: "put its default back", run: func(context.Context) (string, error) {
		var err error
		if alone {
			err = cfg.Set(key, field.DefaultValue())
		} else {
			err = cfg.Drop(global, key)
		}
		if err != nil {
			return "", err
		}
		return "Restored the default for " + key, nil
	}}
}

// Repair that writes the value under the key through the owner of the key, saying how it wrote it
func (j judge) writing(key string, value any, how string) func(context.Context) (string, error) {
	if j.file == nil {
		return nil
	}
	cfg, path := j.cfg, j.file.path
	return func(context.Context) (string, error) {
		if err := cfg.Change(key, value); err != nil {
			return "", err
		}
		return "Wrote " + key + " " + how + " in " + path, nil
	}
}

// Where a person changes the setting by hand: the command that changes it, its row in /settings, or Settings files in /settings for one
// that a page of its own changes or that no list shows
func place(setting config.Setting) string {
	switch {
	case setting.Slash != "":
		return "/" + setting.Slash
	case setting.Custom || setting.Internal:
		return "Settings files in /settings"
	}
	return "/settings"
}

// Whether the entries of a table are judged one by one: they are known things, one value each, or sets of named fields
func byEntry(setting config.Setting) bool {
	if setting.Kind() != config.Table || setting.Entry == nil {
		return false
	}
	return setting.Entry.Names != nil || oneValue(setting.Entry) || setting.Things()
}

// Whether the entries of a table are judged field by field: each is one value, or a set of named fields
func fielded(setting config.Setting) bool {
	return setting.Kind() == config.Table && (oneValue(setting.Entry) || setting.Things())
}

// Whether each entry of a table is one value, its single field declared with no key
func oneValue(entry *config.Entry) bool {
	return entry != nil && len(entry.Fields) == 1 && entry.Fields[0].Key == ""
}

// Whether the name is one of the known things, in any case where the names of the table ignore case
func listed(names []config.Option, name string, ignoreCase bool) bool {
	return slices.ContainsFunc(names, func(option config.Option) bool {
		return option.Value == name || ignoreCase && strings.EqualFold(option.Value, name)
	})
}

// What one entry or one item of the setting is called: its noun, otherwise entry for a table and item for a list
func noun(setting config.Setting) string {
	if setting.Entry != nil && setting.Entry.Noun != "" {
		return setting.Entry.Noun
	}
	if setting.Kind() == config.Table {
		return "entry"
	}
	return "item"
}

// What the setting holds, as a finding names it: a list, or a set of named values
func container(setting config.Setting) string {
	if setting.Kind() == config.Table {
		return "set of named values"
	}
	return "list"
}

// How many items or entries a list or a table holds, with its noun
func count(setting config.Setting, value any) string {
	switch held := value.(type) {
	case []string:
		return strs.Count(len(held), noun(setting))
	case []any:
		return strs.Count(len(held), noun(setting))
	case map[string]any:
		return strs.Count(len(held), noun(setting))
	}
	return strs.Count(0, noun(setting))
}

// Keys of the fields of an entry as a config.yaml writes them, a group of fields once by its name
func fieldNames(entry *config.Entry) []string {
	var out []string
	for _, field := range entry.Fields {
		if head, _, _ := strings.Cut(field.Key, "."); head != "" && !slices.Contains(out, head) {
			out = append(out, head)
		}
	}
	return out
}

// What a value is, as a finding says it
func kindOf(value any) string {
	switch value.(type) {
	case []any:
		return "a list"
	case map[string]any:
		return "a set of named values"
	case string:
		return "text"
	case bool:
		return "true or false"
	case int, int64, uint64, float64:
		return "a number"
	}
	return "something else"
}

// Whether text starts as a JSON list does for a list, or as a JSON table does for a table
func structuredFor(kind config.Kind, text string) bool {
	trimmed := strings.TrimSpace(text)
	switch kind {
	case config.List:
		return strings.HasPrefix(trimmed, "[")
	case config.Table:
		return strings.HasPrefix(trimmed, "{")
	}
	return false
}

// Whether a value of the setting holds a secret that a finding must not show
func secret(setting config.Setting, value any) bool {
	return setting.Secret || !config.Equal(config.Masked(setting, value), value)
}

// Name among the names nearest the one written, as a person mistypes it: at most two letters added, taken away or changed, in any case.
// Empty when none is that near
func nearest(name string, names []string) string {
	best, least := "", 3
	for _, candidate := range names {
		if d := edits(strings.ToLower(name), strings.ToLower(candidate)); d < least {
			best, least = candidate, d
		}
	}
	return best
}

// Letters added, taken away or changed that turn one word into the other
func edits(a, b string) int {
	from, to := []rune(a), []rune(b)
	row := make([]int, len(to)+1)
	for i := range row {
		row[i] = i
	}
	for i := 1; i <= len(from); i++ {
		diagonal := row[0]
		row[0] = i
		for k := 1; k <= len(to); k++ {
			above := row[k]
			change := 1
			if from[i-1] == to[k-1] {
				change = 0
			}
			row[k] = min(row[k]+1, row[k-1]+1, diagonal+change)
			diagonal = above
		}
	}
	return row[len(to)]
}

// Settings a variable decides with a value the setting or the owner of its key does not take, which leaves the setting on its default or
// on a value it calls invalid whatever its file holds. The repair takes the variable out of the profile's .env when that is what sets it
func variables(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	path, dotenv := cfg.EnvPath(), cfg.Dotenv()
	for _, section := range cfg.Sections() {
		for _, setting := range section.Settings {
			source, variable := cfg.Source(setting)
			// The backend check says what is wrong with the variable that names where the settings are kept
			if source != config.FromEnvironment || variable == config.BackendEnv {
				continue
			}
			detail := cfg.Unusable(setting)
			if detail == "" {
				taken, _, _ := setting.Taken(cfg.Getenv(variable))
				checked, err := setting.Check(taken)
				if err == nil {
					err = cfg.Refused(setting.Key, checked)
				}
				if err == nil {
					continue
				}
				detail = doctor.Said(err)
			}
			finding := doctor.Finding{Status: doctor.Warn, Text: variable + " sets " + setting.Title + " to a value it does not take",
				Detail: detail, Key: "variable:" + variable + ":" + setting.Key}
			origin := cfg.EnvOrigin(variable)
			_, inDotenv := dotenv[variable]
			switch {
			case origin != "" && origin == strs.Lower(cfg.Pinner()):
				finding.Fix = "Ask whoever manages this computer to change " + variable + " in the administrator's .env."
				if declarer, ok := cfg.Declarer(); ok {
					declarer.Settings = declarer.Environment
					finding.Fix = declared(declarer, "Change "+variable)
				}
			case origin != "":
				finding.Fix = "Change " + variable + " in " + origin + ", or take it out there."
			case inDotenv && path != "":
				finding.Fix = "Change " + variable + " in " + path + ", or let the doctor take it out."
				finding.Repair = func(context.Context) (string, error) {
					if _, err := cfg.RemoveEnv(variable); err != nil {
						return "", err
					}
					said := "Took " + variable + " out of " + path
					if source, still := cfg.Source(setting); source == config.FromEnvironment {
						return said + ", but " + still + " is set outside it, so it still decides " + setting.Title + ".", nil
					}
					return said + ", so " + setting.Title + " reads its setting again.", nil
				}
			default:
				where := "the environment icebath starts in"
				if _, ok := cfg.LookupProcess(variable); !ok {
					where = "the .env beside icebath or the profile's .op.env"
				}
				finding.Fix = "Change " + variable + " in " + where + ", or take it out."
			}
			out = append(out, finding)
		}
	}
	return out, nil
}

// Whether the .env of the profile reads, and its lines that set nothing as the grammar of a .env reads them: a name with no =, a quote
// never closed, words after a closing quote
func env(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	path := cfg.EnvPath()
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		fix := "Run the Keys file check in /doctor again in a moment, as a read can fail while another program holds the file."
		if errors.Is(err, fs.ErrPermission) {
			fix = "Give the user icebath runs as the right to read and write " + path + "."
		}
		return []doctor.Finding{{Status: doctor.Fail, Text: "The profile's keys file can't be read", Detail: doctor.Said(err), Fix: fix,
			Key: "unreadable"}}, nil
	}
	text := config.Recoded(data)
	malformed := config.Malformed(text)
	var out []doctor.Finding
	for _, n := range idle(text) {
		fix := fmt.Sprintf("Write line %d of %s as NAME=value, or take it out.", n, path)
		if slices.Contains(malformed, n) {
			fix = fmt.Sprintf("Close every quote on line %d of %s and put nothing after a closing quote but a comment, or take the line out.",
				n, path)
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: fmt.Sprintf("Line %d of the keys file sets nothing", n), Detail: path,
			Fix: fix, Key: fmt.Sprintf("line:%d", n)})
	}
	return out, nil
}

// Lines of a .env text, counted from 1, that no assignment reads and that are neither blank nor a comment, lines ending at \r\n, \n or \r
func idle(text []byte) []int {
	starts := []int{0}
	for i := 0; i < len(text); i++ {
		switch {
		case text[i] == '\r' && i+1 < len(text) && text[i+1] == '\n':
			i++
			starts = append(starts, i+1)
		case text[i] == '\n' || text[i] == '\r':
			starts = append(starts, i+1)
		}
	}
	read := make([]bool, len(starts))
	for _, one := range config.Assignments(text) {
		for n := lineOf(starts, one.Start); n <= lineOf(starts, one.End); n++ {
			read[n] = true
		}
	}
	var out []int
	for n, start := range starts {
		end := len(text)
		if n+1 < len(starts) {
			end = starts[n+1]
		}
		line := strings.TrimSpace(string(bytes.TrimPrefix(text[start:end], []byte("\xef\xbb\xbf"))))
		if !read[n] && line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, n+1)
		}
	}
	return out
}

// Line, counted from 0, that the byte at the offset is on, by where each line starts
func lineOf(starts []int, offset int) int {
	n, found := slices.BinarySearch(starts, offset)
	if !found {
		n--
	}
	return n
}

// Values the administrator pins, or a system such as NixOS declares, that no setting takes or that do not read as they are written, which
// icebath ignores, each entry of a table among them
func pins(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	pinner, fix := "The administrator's settings", func(key string) string {
		return "Ask whoever manages this computer to correct " + key + " in the administrator's config.yaml."
	}
	if declarer, ok := cfg.Declarer(); ok {
		pinner, fix = declarer.By+"'s settings", func(key string) string {
			return declared(declarer, "Correct "+key)
		}
	}
	j := judge{cfg: cfg, fix: fix}
	walk(cfg, cfg.Pins(), "", func(key string, value any) {
		_, setting, known := cfg.Setting(key)
		if !known {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: pinner + " pin " + key + ", which is not a setting", Fix: fix(key),
				Key: "stray:" + key})
			return
		}
		out = append(out, j.value(setting, key, setting.Title, "", value, reset{})...)
	})
	return out, nil
}

// What a user does about a value a system declares: the change, where it is declared, and the command that puts it in place
func declared(declarer config.Declarer, change string) string {
	words := change
	if declarer.Settings != "" {
		words += " in " + declarer.Settings
	}
	words += " of your " + declarer.By + " configuration"
	if declarer.Apply != "" {
		words += ", then run " + declarer.Apply
	}
	return words + "."
}

// Values the profile's own settings or those every profile shares hold under a key the administrator pins or a system declares: a change
// a person made that never takes, as the pin wins over it. Repair takes the value out of the file that holds it
func shadowed(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	by := "the administrator"
	declarer, isDeclared := cfg.Declarer()
	if isDeclared {
		by = declarer.By
	}
	for _, key := range cfg.ManagedKeys() {
		if !cfg.Holds(key) {
			continue
		}
		global := cfg.Global(key)
		where, _ := cfg.Destination(key)
		fix := "Take " + key + " out of " + where + ", since " + by + " decides it."
		if isDeclared {
			fix = "Take " + key + " out of " + where + ". " + declared(declarer, "Change it")
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Your settings hold " + key + ", which " + by + " decides, so your value " +
			"is not used", Detail: where, Key: "held:" + key, Fix: fix,
			Repair: func(context.Context) (string, error) {
				if err := cfg.Drop(global, key); err != nil {
					return "", err
				}
				return "Took " + key + " out of " + where + ".", nil
			}})
	}
	return out, nil
}
