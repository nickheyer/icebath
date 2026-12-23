package doctor

import (
	"bytes"
	"cmp"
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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct{}

// Register adds configuration checks for config files, keys, variables, .env, and managed pins.
func Register(host *doctor.Doctor) {
	host.Register(checks{})
}

func (checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "config.backend", Title: "Config storage", Area: doctor.AreaSettings, Order: 10, Run: backend},
		{Name: "config.files", Title: "Config files", Area: doctor.AreaSettings, Order: 20, Run: files},
		{Name: "config.keys", Title: "Settings", Area: doctor.AreaSettings, Order: 30, Run: keys},
		{Name: "config.variables", Title: "Settings variables", Area: doctor.AreaSettings, Order: 35, Run: variables},
		{Name: "config.env", Title: "Keys file", Area: doctor.AreaSettings, Order: 40, Run: env},
		{Name: "config.pins", Title: "Managed settings", Area: doctor.AreaSettings, Order: 50, Run: pins},
		{Name: "config.shadowed", Title: "Overridden settings", Area: doctor.AreaSettings, Order: 60, Run: shadowed},
	}
}

// backend validates the configured settings backend, Remote Config connectivity, and ignored-config flags.
func backend(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	name, err := cfg.Backend()
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The settings backend variable has an unknown value",
			Detail: doctor.Said(err), Fix: "Set " + config.BackendEnv + " to file or remote, or unset it.", Key: "variable"}}, nil
	}
	var out []doctor.Finding
	if cfg.Ignored() {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Settings files are ignored for this run", Detail: config.IgnoreEnv,
			Fix: "Start icebath without " + config.IgnoreEnv + " to use your settings files and let /doctor repair them.", Key: "ignored"})
	}
	if name != "remote" {
		return out, nil
	}
	if err := cfg.Usable(cfg.Profile()); err != nil {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Remote Config cannot serve this profile's settings", Detail: doctor.Said(err),
			Fix: "Verify the Remote Config URL and credentials in the environment, and check that the service responds.", Key: "remote"})
	} else {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Settings are loaded from Remote Config", Detail: cfg.RemoteState()})
	}
	if path := cfg.IgnoredPins(); path != "" {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Managed config.yaml has no effect", Detail: path,
			Fix: fmt.Sprintf("Remove %s. While %s is set to remote, settings and locks come only from Remote Config.", path, config.BackendEnv),
			Key: "ignored-pins"})
	}
	return out, nil
}

// scope identifies a config file scope and its display title.
type scope struct {
	path   string
	global bool
	title  string
	// remote marks the profile's remote settings, which Remote Config stores and path only names
	remote bool
}

// scopes returns the shared config file and, when file-backed, the profile's own config file.
func scopes(cfg *config.Config) []scope {
	shared, own := cfg.Files()
	out := []scope{{path: shared, global: true, title: "Shared config.yaml"}}
	if own != "" {
		out = append(out, scope{path: own, title: "Profile " + cfg.Profile() + " config.yaml"})
	}
	return out
}

// files checks that each config file is readable and parses as valid YAML, offering backup restoration if broken.
func files(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	var missing []scope
	for _, file := range scopes(cfg) {
		data, err := os.ReadFile(file.path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			missing = append(missing, file)
			continue
		case err != nil:
			fix := "Another process may have locked the file, so run the Config files check in /doctor again in a moment."
			if errors.Is(err, fs.ErrPermission) {
				fix = "Grant read and write permissions on " + file.path + " to the user running icebath."
			}
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: file.title + " cannot be read", Detail: doctor.Said(err),
				Fix: fix + meanwhile(cfg, file.global), Key: "unreadable:" + file.path})
			continue
		}
		problem := config.Problem(data)
		if problem == nil {
			continue
		}
		finding := doctor.Finding{Status: doctor.Fail, Text: file.title + " failed to parse", Detail: doctor.Said(problem),
			Fix: "Fix " + file.path + " from /settings files or in a text editor, then re-run the Config files check in /doctor." +
				meanwhile(cfg, file.global), Key: "broken:" + file.path}
		if good := goodCopy(file.path); good != "" {
			path := file.path
			finding.Fix = "Fix " + path + " from /settings files or in a text editor, or let /doctor restore the last working backup." +
				meanwhile(cfg, file.global)
			finding.Repair = func(context.Context) (string, error) { return restore(cfg, path, good) }
		}
		out = append(out, finding)
	}
	if len(out) == 0 && len(missing) == len(scopes(cfg)) && !cfg.Ignored() && cfg.Local() {
		// No file at all is valid, since every setting has a default, but there is nothing to open and edit until one exists.
		path := missing[0].path
		return []doctor.Finding{{Status: doctor.Note, Text: "No settings file yet, so every setting uses its default", Detail: path,
			Key: "seed", Fix: "Change any setting in /settings to create it, or let /doctor create an empty one to edit.",
			Repair: func(context.Context) (string, error) {
				if fsx.Exists(path) {
					return "The settings file already exists.", nil
				}
				if err := fsx.Write(path, []byte(settingsHeader), 0o600); err != nil {
					return "", err
				}
				return "Created " + path + ". Settings you leave out keep their defaults.", nil
			}}}, nil
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "All config files are readable and valid"})
	}
	return out, nil
}

// keysHeader is the content of a keys file the doctor creates, a comment line the .env reader skips.
const keysHeader = "# icebath keys for this profile, one NAME=value line each. Keys saved in /settings are written here.\n"

// settingsHeader is the content of a settings file the doctor creates, a comment that parses as an empty document.
const settingsHeader = "# icebath settings. Change them in /settings or edit this file. Settings left out keep their defaults.\n"

// meanwhile describes which fallback settings icebath uses until a broken config file is repaired.
func meanwhile(cfg *config.Config, global bool) string {
	failed, ok := errors.AsType[*config.ReadError](cfg.Failed(global))
	if !ok {
		return ""
	}
	switch failed.Fallback {
	case config.LastGood:
		return " Until then, icebath uses the settings from before the edit."
	case config.GoodCopy:
		return " Until then, icebath uses the last working settings."
	}
	return " Until then, icebath uses the default settings."
}

// goodCopy returns the newest valid backup for path, or "".
func goodCopy(path string) string {
	for _, copied := range config.Backups(path, config.Good) {
		if data, err := os.ReadFile(copied); err == nil && config.Problem(data) == nil {
			return copied
		}
	}
	return ""
}

// restore replaces path with good while preserving the broken file as a corrupt backup.
func restore(cfg *config.Config, path, good string) (string, error) {
	data, err := os.ReadFile(good)
	if err != nil {
		return "", err
	}
	kept := config.Backup(path, config.Corrupt, config.BackupKeep)
	if err := fsx.Keep(path, data, 0o600, profile.Settled(cfg).Kept != ""); err != nil {
		return "", err
	}
	said := "Restored " + filepath.Base(good) + " to " + path
	if kept != "" {
		said += "; saved broken file as " + kept
	}
	return said, nil
}

// keyScopes returns the scopes whose keys the keys check judges: the settings files, and the profile's remote settings when Remote
// Config stores them, which have no file to edit, so every repair the check offers there runs through /doctor.
func keyScopes(cfg *config.Config) []scope {
	out := scopes(cfg)
	if _, own := cfg.Files(); own == "" && cfg.Profile() != "" {
		out = append(out, scope{path: "the remote settings of profile " + cfg.Profile(), title: "Profile " + cfg.Profile() + " remote settings",
			remote: true})
	}
	return out
}

// keys checks config files for unknown keys, misplaced scopes, and unparseable or invalid values, offering automated repairs.
func keys(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, file := range keyScopes(cfg) {
		// Broken files run on fallback state, so repairing keys directly would overwrite unrelated config.
		if _, broken := errors.AsType[*config.ReadError](cfg.Failed(file.global)); broken {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: file.title + " was skipped until it parses",
				Fix: "Fix the error reported by the Config files check in /doctor, then re-run this check.", Key: "unchecked:" + file.path})
			continue
		}
		j := judge{cfg: cfg, file: &file}
		walk(cfg, cfg.Held(file.global), "", func(key string, value any) {
			out = append(out, j.key(key, value)...)
		})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "All config file keys and values are valid"})
	}
	return out, nil
}

// walk visits every setting, table setting, or unknown key in tree in sorted key order.
func walk(cfg *config.Config, tree map[string]any, prefix string, see func(key string, value any)) {
	names := make([]string, 0, len(tree))
	for name := range tree {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		key, value := prefix+config.Escape(name), tree[name]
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

// judge validates keys and values for a file scope or managed pins.
type judge struct {
	cfg *config.Config
	// file is the config file being checked, or nil for managed pins.
	file *scope
	// fix returns remediation instructions for pinned keys.
	fix func(key string) string
}

// reset describes an automated repair for an invalid setting value.
type reset struct {
	offer string
	run   func(context.Context) (string, error)
}

// key validates a single key in a config file for existence, scope placement, and value validity.
func (j judge) key(key string, value any) []doctor.Finding {
	cfg, file := j.cfg, j.file
	name, ref := "The "+cfg.Profile()+" profile config.yaml", key+"@profile"
	switch {
	case file.global:
		name, ref = "The shared config.yaml", key+"@shared"
	case file.remote:
		name = "The remote settings of profile " + cfg.Profile()
	}
	section, setting, known := cfg.Setting(key)
	switch {
	case !known:
		return []doctor.Finding{{Status: doctor.Warn, Text: name + " contains unknown key " + key, Key: "stray:" + ref,
			Fix: "Remove " + key + " from " + file.path + ", or fix its spelling. See /settings for valid keys.",
			Repair: func(context.Context) (string, error) {
				return "Removed " + key + " from " + file.path, cfg.Drop(file.global, key)
			}}}
	case cfg.Global(key) != file.global:
		where := "a profile config.yaml"
		if cfg.Global(key) {
			where = "the shared config.yaml"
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
	return j.value(section, setting, key, setting.Title, place(section, setting), value, j.restoring(key))
}

// value validates a setting or table-entry field against environment expansion, type parsing, and owner rules.
func (j judge) value(section config.Section, setting config.Setting, key, label, where string, value any, reset reset) []doctor.Finding {
	// Tables validated field by field report unresolved references on the specific field rather than the parent table.
	if j.file != nil && !fielded(setting) {
		if unset := j.cfg.Unset(setting, value); unset != "" {
			return []doctor.Finding{j.finding(doctor.Warn, label+" references an unset variable", key+": "+unset, "unset",
				"Define the variable, or update "+key+" in "+where+".", key, nil)}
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
			return j.entries(section, setting, key, table)
		}
		// Each record of a list whose records declare fields needs the fields every record needs, as an entry of a table does.
		if records, ok := value.([]any); ok && setting.Kind() == config.List && setting.Entry != nil {
			var out []doctor.Finding
			for i, record := range records {
				out = append(out, j.needed(setting, key+"."+fmt.Sprint(i), fmt.Sprint(i+1), record)...)
			}
			return out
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

// read returns value with variable references expanded for config files, or verbatim for pins.
func (j judge) read(value any) any {
	if j.file == nil {
		return value
	}
	return j.cfg.Expanded(value)
}

// unread diagnoses why value cannot be parsed or accepted by setting, returning nil for benign empty values.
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
		return fmt.Errorf("Pinned values are read verbatim, so %s is not expanded.", text)
	}
	read := j.read(value)
	if guarded, err := setting.Check(read); err == nil {
		read = guarded
	}
	return j.cfg.Refused(key, read)
}

// written emits a note when a list or map is stored as a JSON-encoded string and offers to rewrite it natively.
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
	return []doctor.Finding{j.finding(doctor.Note, label+" is written as a string, which icebath parses as "+size, key, "text",
		"Write it as a "+what+" in "+j.path()+", or let /doctor convert it.", key, j.writing(key, value, "as a "+what+" with "+size))}
}

// quoted emits a warning when a quoted string looks like a YAML/JSON list or map that failed native parsing.
func (j judge) quoted(setting config.Setting, key, label, where, text string, reset reset) []doctor.Finding {
	var parsed any
	if yaml.Unmarshal([]byte(text), &parsed) != nil {
		return nil
	}
	// Preserve variable references in the repaired value while validating the expanded value.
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
		// Said as /settings says it: a table by its count, a list item by item, an address without its credentials.
		detail += ": " + valueSaid(setting, parsed)
	}
	what := container(setting)
	return []doctor.Finding{j.finding(doctor.Warn, label+" is written as a string that icebath cannot parse as a "+what+", so the default applies", detail,
		"quoted", "Write it as a "+what+" in "+j.path()+", or let /doctor convert it.", key,
		j.writing(key, value, "as a "+what+" with "+count(setting, value)))}
}

// partial emits a warning when a list contains invalid items alongside valid ones and offers to strip the invalid items.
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
		detail += ": invalid items: " + itemsSaid(setting, left)
	}
	return []doctor.Finding{j.finding(doctor.Warn, label+" contains invalid items", detail, "items",
		"Update "+key+" in "+where+", or let /doctor remove the invalid items.", key,
		j.writing(key, checked, "with "+count(setting, checked)))}
}

// kept partitions list items into valid deduplicated items and rejected items.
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

// refused builds a warning finding for a value rejected by its setting or key owner.
func (j judge) refused(label, key, where string, err error, reset reset) doctor.Finding {
	return j.finding(doctor.Warn, label+" has an invalid value", key+": "+doctor.Said(err), "refused",
		"Update "+key+" in "+where+", or let /doctor "+reset.offer+".", key, reset.run)
}

// entries validates each entry of a structured table setting by entry name and declared fields.
func (j judge) entries(section config.Section, table config.Setting, key string, held map[string]any) []doctor.Finding {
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
			continue
		case oneValue(entry):
			field, ok := table.Part(config.Escape(name))
			if !ok {
				continue
			}
			if field.Supplies == nil {
				field.Supplies = table.Supplies
			}
			out = append(out, j.value(section, field, at, field.Title+" for "+noun(table)+" "+name, fieldPlace(section, table, field), value, j.removing(at))...)
		case table.Things():
			out = append(out, j.fields(section, table, at, name, "", entry, value)...)
		}
		out = append(out, j.needed(table, at, name, value)...)
	}
	return out
}

// needed reports each field every entry of table needs that value, the entry name at key at, leaves blank.
func (j judge) needed(table config.Setting, at, name string, value any) []doctor.Finding {
	if value == nil {
		return nil
	}
	var out []doctor.Finding
	for _, field := range table.Needed(value) {
		set := at
		if field.Key != "" {
			set = at + "." + field.Key
		}
		title := cmp.Or(field.Title, field.Key)
		out = append(out, j.finding(doctor.Warn, "The "+noun(table)+" "+name+" in "+table.Title+" has no "+title, set+": every "+noun(table)+
			" needs "+title+".", "needed", "Set "+set+" in "+j.path()+", or remove the "+noun(table)+".", set, nil))
	}
	return out
}

// fields validates all declared fields and nested field groups of a table entry.
func (j judge) fields(section config.Section, table config.Setting, at, name, group string, entry *config.Entry, value any) []doctor.Finding {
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
			out = append(out, j.fields(section, table, fieldAt, name, group+part+".", declared.Entry, held[part])...)
			continue
		}
		field, ok := table.EntryField(config.Escape(name) + "." + group + part)
		if !ok {
			continue
		}
		if field.Supplies == nil {
			field.Supplies = table.Supplies
		}
		out = append(out, j.value(section, field, fieldAt, field.Title+" for "+noun(table)+" "+name, fieldPlace(section, table, field), held[part],
			j.defaulting(fieldAt, field, held))...)
	}
	return out
}

// shapeless reports a table entry or field group that is not a map, offering JSON/YAML conversion or removal.
func (j judge) shapeless(table config.Setting, at, name, group string, entry *config.Entry, value any) doctor.Finding {
	subject := "The " + noun(table) + " " + name + " in " + table.Title
	if group != "" {
		subject = "The " + strings.TrimSuffix(group, ".") + " fields for " + noun(table) + " " + name
	}
	detail := at + ": expected a map with fields " + strs.And(fieldNames(entry)) + "."
	if text, ok := value.(string); ok && structuredFor(config.Table, text) {
		var parsed any
		if yaml.Unmarshal([]byte(text), &parsed) == nil {
			if named, isTable := parsed.(map[string]any); isTable {
				return j.finding(doctor.Warn, subject+" is written as a string instead of a map", detail, "text",
					"Write it as a map in "+j.path()+", or let /doctor convert it.", at,
					j.writing(at, named, "as a map"))
			}
		}
	}
	return j.finding(doctor.Warn, subject+" is "+kindOf(value)+", so it is treated as empty", detail, "shape",
		"Write it as a map in "+j.path()+", or let /doctor remove it.", at, j.removing(at).run)
}

// unknown reports an unrecognized table entry name with a close-match suggestion when available.
func (j judge) unknown(table config.Setting, at, name string, names []config.Option) doctor.Finding {
	values := make([]string, len(names))
	for i, option := range names {
		values[i] = option.Value
	}
	nouns := strs.Plural(noun(table))
	detail := at
	if len(values) > 0 {
		detail += ": valid " + nouns + " are " + strs.And(values) + "."
	}
	// A name of something that is not running now, which lists it again once it runs, is kept: removing the entry would lose what it
	// sets there, such as the tools a place turns off, which would then be on.
	if table.Entry != nil && table.Entry.Away != nil && table.Entry.Away(j.cfg, name) {
		said := detail
		if len(values) == 0 {
			said += "."
		}
		return j.finding(doctor.Note, table.Title+" contains "+noun(table)+" "+name+", which nothing running offers now", said+" It may "+
			"belong to an extension that is not running, and applies when it runs.", "entry", "If "+name+" is a mistake, remove it from "+
			j.path()+".", at, nil)
	}
	fix := "Rename it to a valid " + noun(table) + " in " + j.path() + ", or let /doctor remove it."
	if near := nearest(name, values); near != "" {
		fix = "Rename it to " + near + " in " + j.path() + " if intended, or let /doctor remove it."
	}
	return j.finding(doctor.Warn, table.Title+" contains unknown "+noun(table)+" "+name+", which is ignored", detail, "entry", fix,
		at, j.removing(at).run)
}

// finding constructs a doctor.Finding, substituting admin fix instructions and omitting repairs for pinned values.
func (j judge) finding(status doctor.Status, text, detail, name, fix, key string, repair func(context.Context) (string, error)) doctor.Finding {
	finding := doctor.Finding{Status: status, Text: text, Detail: detail, Key: name + ":" + j.ref(key)}
	if j.file == nil {
		finding.Fix = j.fix(key)
		return finding
	}
	finding.Fix, finding.Repair = fix, repair
	return finding
}

// ref formats the finding key suffix with its config scope.
func (j judge) ref(key string) string {
	switch {
	case j.file == nil:
		return key
	case j.file.global:
		return key + "@shared"
	}
	return key + "@profile"
}

// path returns the config file path for file scopes, or "" for pins.
func (j judge) path() string {
	if j.file == nil {
		return ""
	}
	return j.file.path
}

// restoring returns a repair that drops key from the config file to restore its default.
func (j judge) restoring(key string) reset {
	if j.file == nil {
		return reset{}
	}
	cfg, global := j.cfg, j.file.global
	return reset{offer: "restore its default", run: func(context.Context) (string, error) {
		if err := cfg.Drop(global, key); err != nil {
			return "", err
		}
		return "Restored the default for " + key, nil
	}}
}

// removing returns a repair that deletes key via cfg.Change.
func (j judge) removing(key string) reset {
	if j.file == nil {
		return reset{}
	}
	cfg, path := j.cfg, j.file.path
	return reset{offer: "remove it", run: func(context.Context) (string, error) {
		if err := cfg.Change(key, nil); err != nil {
			return "", err
		}
		return "Removed " + key + " from " + path, nil
	}}
}

// defaulting returns a repair that resets a table field to its default while preserving single-field entries.
func (j judge) defaulting(key string, field config.Setting, entry map[string]any) reset {
	if j.file == nil {
		return reset{}
	}
	cfg, global, alone := j.cfg, j.file.global, len(entry) == 1
	return reset{offer: "restore its default", run: func(context.Context) (string, error) {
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

// writing returns a repair that updates key to value and reports the format summary.
func (j judge) writing(key string, value any, how string) func(context.Context) (string, error) {
	if j.file == nil {
		return nil
	}
	cfg, path := j.cfg, j.file.path
	return func(context.Context) (string, error) {
		if err := cfg.Change(key, value); err != nil {
			return "", err
		}
		return "Updated " + key + " " + how + " in " + path, nil
	}
}

// place returns where a person edits setting: its slash command, the settings of the feature that manages it in their icebath client,
// /settings, or the settings files /settings files names.
func place(section config.Section, setting config.Setting) string {
	if setting.Slash != "" {
		return "/" + setting.Slash
	}
	if domain := config.EffectiveDomain(section, setting); domain != nil {
		return domainPlace(domain)
	}
	switch {
	case setting.Custom:
		if section.Title != "" {
			return "the " + section.Title + " settings of your icebath client"
		}
		return "/settings files"
	case setting.Internal:
		return "/settings files"
	}
	return "/settings"
}

// fieldPlace returns where a person edits a field of a table entry, preferring what the field declares over the parent table.
func fieldPlace(section config.Section, table, field config.Setting) string {
	if field.Slash != "" {
		return "/" + field.Slash
	}
	if field.Domain != nil {
		return domainPlace(field.Domain)
	}
	return place(section, table)
}

// domainPlace formats actionable guidance from domain metadata for editing a domain-owned setting.
func domainPlace(domain *config.Domain) string {
	target := strings.TrimSpace(domain.Label)
	if target == "" && domain.Domain != "" {
		target = strings.ReplaceAll(strings.TrimSpace(domain.Domain), ".", " ")
	}
	if target == "" {
		return "/settings"
	}
	where := "the " + target + " settings"
	if resource := strings.TrimSpace(domain.Resource); resource != "" {
		where += " for " + resource
	}
	return where + " of your icebath client"
}

// byEntry reports whether a table setting validates its entries individually.
func byEntry(setting config.Setting) bool {
	if setting.Kind() != config.Table || setting.Entry == nil {
		return false
	}
	return setting.Entry.Names != nil || oneValue(setting.Entry) || setting.Things()
}

// fielded reports whether a table setting validates individual entry values or declared fields.
func fielded(setting config.Setting) bool {
	return setting.Kind() == config.Table && (oneValue(setting.Entry) || setting.Things())
}

// oneValue reports whether a table entry consists of a single unnamed value field.
func oneValue(entry *config.Entry) bool {
	return entry != nil && len(entry.Fields) == 1 && entry.Fields[0].Key == ""
}

// listed reports whether name matches any option in names, optionally case-insensitively.
func listed(names []config.Option, name string, ignoreCase bool) bool {
	return slices.ContainsFunc(names, func(option config.Option) bool {
		return option.Value == name || ignoreCase && strings.EqualFold(option.Value, name)
	})
}

// noun returns the item/entry noun for setting.
func noun(setting config.Setting) string {
	if setting.Entry != nil && setting.Entry.Noun != "" {
		return setting.Entry.Noun
	}
	if setting.Kind() == config.Table {
		return "entry"
	}
	return "item"
}

// container returns a human-readable container type label ("map" or "list") for setting.
func container(setting config.Setting) string {
	if setting.Kind() == config.Table {
		return "map"
	}
	return "list"
}

// count formats the element count of value using setting's item noun.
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

// fieldNames returns the top-level field keys declared in entry.
func fieldNames(entry *config.Entry) []string {
	var out []string
	for _, field := range entry.Fields {
		if head, _, _ := strings.Cut(field.Key, "."); head != "" && !slices.Contains(out, head) {
			out = append(out, head)
		}
	}
	return out
}

// kindOf returns a human-readable type description for value.
func kindOf(value any) string {
	switch value.(type) {
	case []any:
		return "a list"
	case map[string]any:
		return "a map"
	case string:
		return "a string"
	case bool:
		return "a boolean"
	case int, int64, uint64, float64:
		return "a number"
	}
	return "an unsupported type"
}

// structuredFor reports whether text begins with a JSON delimiter matching kind.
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

// secret reports whether value contains secret data that diagnostics should redact.
func secret(setting config.Setting, value any) bool {
	return setting.Secret || !config.Equal(config.Masked(setting, value), value)
}

// nearest returns the closest candidate within edit distance 2 (case-insensitive), or "".
func nearest(name string, names []string) string {
	best, least := "", 3
	for _, candidate := range names {
		if d := edits(strings.ToLower(name), strings.ToLower(candidate)); d < least {
			best, least = candidate, d
		}
	}
	return best
}

// edits computes the Levenshtein edit distance between strings a and b.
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

// variables reports environment variables that override settings with invalid values, offering removal when set in the profile .env.
func variables(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	path, dotenv := cfg.EnvPath(), cfg.Dotenv()
	for _, section := range cfg.Sections() {
		for _, setting := range section.Settings {
			source, variable := cfg.Source(setting)
			// BackendEnv is checked separately by the backend check.
			if source != config.FromEnvironment || variable == config.BackendEnv {
				continue
			}
			detail := cfg.Unusable(setting)
			if detail == "" {
				taken, _, _ := setting.EnvTaken(variable, cfg.Getenv(variable))
				checked, err := setting.Check(taken)
				if err == nil {
					err = cfg.Refused(setting.Key, checked)
				}
				if err == nil {
					if ghost, ok := ghosted(cfg, setting, variable, checked, dotenv); ok {
						out = append(out, ghost)
					}
					continue
				}
				detail = doctor.Said(err)
			}
			finding := doctor.Finding{Status: doctor.Warn, Text: variable + " sets " + setting.Title + " to an invalid value",
				Detail: detail, Key: "variable:" + variable + ":" + setting.Key}
			origin := cfg.EnvOrigin(variable)
			_, inDotenv := dotenv[variable]
			switch {
			case origin != "" && origin == strs.Lower(cfg.Pinner()):
				finding.Fix = "Ask your administrator to update " + variable + " in the managed .env."
				if declarer, ok := cfg.Declarer(); ok {
					declarer.Settings = declarer.Environment
					finding.Fix = declared(declarer, "Update "+variable)
				}
			case origin != "":
				finding.Fix = "Update or unset " + variable + " in " + origin + "."
			case inDotenv && path != "" && setting.Secret:
				// The value is a secret the settings file does not hold, so removing the line would lose it.
				finding.Fix = "Correct " + variable + " in " + path + "."
			case inDotenv && path != "":
				finding.Fix = "Update " + variable + " in " + path + ", or let /doctor remove it."
				finding.Repair = func(context.Context) (string, error) {
					copied, err := unset(cfg, variable)
					if err != nil {
						return "", err
					}
					said := "Removed " + variable + " from " + path + " after saving a copy as " + copied
					if source, still := cfg.Source(setting); source == config.FromEnvironment {
						return said + ", but " + still + " is still set externally and overrides " + setting.Title + ".", nil
					}
					return said + ", so " + setting.Title + " now uses its configured value.", nil
				}
			default:
				where := "the process environment"
				if _, ok := cfg.LookupProcess(variable); !ok {
					where = "the project .env or the profile .op.env"
				}
				finding.Fix = "Update or unset " + variable + " in " + where + "."
			}
			out = append(out, finding)
		}
	}
	return out, nil
}

// ghosted reports a variable in the profile .env that silently overrides a different value the settings file stores for the same
// setting. An earlier setup that wrote both, followed by an edit of the settings file alone, leaves the .env value in force while the
// file reads as if its value applied. A value the settings file takes from the same variable is not a ghost, and neither is a .env line
// that another source of the variable already outranks.
func ghosted(cfg *config.Config, setting config.Setting, variable string, value any, dotenv map[string]string) (doctor.Finding, bool) {
	path := cfg.EnvPath()
	written, inDotenv := dotenv[variable]
	stored := cfg.Stored(setting.Key)
	if !inDotenv || path == "" || stored == nil || cfg.EnvOrigin(variable) != "" ||
		strings.TrimSpace(cfg.Getenv(variable)) != strings.TrimSpace(written) {
		return doctor.Finding{}, false
	}
	taken, set, _ := setting.Taken(cfg.Expanded(stored))
	if !set {
		return doctor.Finding{}, false
	}
	kept, err := setting.Check(taken)
	if err != nil || config.Equal(kept, value) {
		return doctor.Finding{}, false
	}
	where, _ := cfg.Destination(setting.Key)
	finding := doctor.Finding{Status: doctor.Warn, Text: variable + " in .env overrides " + setting.Title + " in your settings",
		Key: "ghost:" + variable + ":" + setting.Key}
	if secret(setting, value) || secret(setting, kept) {
		// The settings file holds only its own secret, so the .env one is never removed for the person.
		finding.Fix = "Remove " + variable + " from " + path + " if the value in " + where + " is the right one, or remove " +
			setting.Key + " from " + where + " if the .env value is."
		return finding, true
	}
	// The settings value is said as written, so a variable it references is named and never printed as what it holds.
	finding.Detail = ".env sets " + valueSaid(setting, value) + ", " + where + " sets " + valueSaid(setting, stored)
	finding.Fix = "Remove " + variable + " from " + path + " so the value in " + where + " applies, or let /doctor remove it."
	finding.Repair = func(context.Context) (string, error) {
		copied, err := unset(cfg, variable)
		if err != nil {
			return "", err
		}
		said := "Removed " + variable + " from " + path + " after saving a copy as " + copied
		if source, still := cfg.Source(setting); source == config.FromEnvironment {
			return said + ", but " + still + " is still set elsewhere and overrides " + setting.Title + ".", nil
		}
		return said + ", so " + setting.Title + " uses the value in " + where + ".", nil
	}
	return finding, true
}

// valueSaid says a value a finding quotes, as /settings says it. A table and a list of records are said by how many entries they hold,
// so no value of an entry is printed, whatever its name suggests. A list of texts is said item by item and anything else as typed, an
// address without its credentials or fragment and with its query but for the value of a parameter that names a credential
// (security.Keyless), so two values a finding sets side by side that differ in their query read apart.
func valueSaid(setting config.Setting, value any) string {
	noun := "entries"
	if setting.Entry != nil && setting.Entry.Noun != "" {
		noun = strs.Plural(setting.Entry.Noun)
	}
	_, records := setting.Default.([]any)
	switch held := value.(type) {
	case map[string]any:
		if setting.Kind() == config.Table {
			return strs.Counted(float64(len(held)), noun)
		}
	case []any:
		if setting.Kind() == config.List && records {
			return strs.Counted(float64(len(held)), noun)
		}
		if setting.Kind() == config.List {
			return itemsSaid(setting, held)
		}
	case []string:
		if setting.Kind() == config.List {
			items := make([]any, len(held))
			for i, item := range held {
				items[i] = item
			}
			return itemsSaid(setting, items)
		}
	}
	return strs.Typed(security.Keyless(setting, fmt.Sprint(value)))
}

// itemsSaid says each item of setting's list of texts as typed, an address as security.Keyless says it, as the items joined in one text
// neither parse as one address nor stay apart when they do.
func itemsSaid(setting config.Setting, items []any) string {
	said := make([]string, len(items))
	for i, item := range items {
		switch item.(type) {
		case map[string]any:
			// An item written as a set of named values is said by its shape, so none of its values is printed.
			said[i] = "a set of named values"
		case []any:
			said[i] = "a list"
		default:
			said[i] = strs.Typed(security.Keyless(setting, fmt.Sprint(item)))
		}
	}
	return strs.And(said)
}

// envCopy is the backup reason of a keys file copy the doctor saves before it removes a line.
const envCopy = "doctor"

// unset removes variable from the profile .env after saving a copy of the file, and returns the copy's path. Nothing is removed when the
// copy cannot be saved.
func unset(cfg *config.Config, variable string) (string, error) {
	path := cfg.EnvPath()
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("Could not read %s, so nothing was removed: %w", path, err)
	}
	copied := config.Backup(path, envCopy, config.BackupKeep)
	if saved := config.Backups(path, envCopy); copied == "" && len(saved) > 0 {
		// An unchanged file keeps its newest copy, and any other empty answer means the copy failed.
		if held, err := os.ReadFile(saved[0]); err == nil && bytes.Equal(held, data) {
			copied = saved[0]
		}
	}
	if copied == "" {
		return "", fmt.Errorf("Could not save a copy of %s in %s, so nothing was removed. Check that the folder is writable.", path,
			config.BackupsDir(path))
	}
	if _, err := cfg.RemoveEnv(variable); err != nil {
		return "", err
	}
	return copied, nil
}

// env validates that the profile's .env file is readable and flags non-comment lines without valid assignments.
func env(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	path := cfg.EnvPath()
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if !cfg.Local() || cfg.Ignored() || !fsx.IsDir(filepath.Dir(path)) {
			return nil, nil
		}
		return []doctor.Finding{{Status: doctor.Note, Text: "No keys file yet, so keys come only from settings and the environment",
			Detail: path, Key: "seed", Fix: "Save a key in /settings to create it, or let /doctor create an empty one to edit.",
			Repair: func(context.Context) (string, error) {
				if fsx.Exists(path) {
					return "The keys file already exists.", nil
				}
				// Readable by this account alone, since the keys written into it later are secrets.
				if err := fsx.Write(path, []byte(keysHeader), 0o600); err != nil {
					return "", err
				}
				return "Created " + path + ". Add one NAME=value line per key.", nil
			}}}, nil
	case err != nil:
		fix := "Another process may have locked the file, so run the Keys file check in /doctor again in a moment."
		if errors.Is(err, fs.ErrPermission) {
			fix = "Grant read and write permissions on " + path + " to the user running icebath."
		}
		return []doctor.Finding{{Status: doctor.Fail, Text: "The profile's keys file cannot be read", Detail: doctor.Said(err), Fix: fix,
			Key: "unreadable"}}, nil
	}
	text := config.Recoded(data)
	malformed := config.Malformed(text)
	var out []doctor.Finding
	for _, n := range idle(text) {
		fix := fmt.Sprintf("Format line %d of %s as NAME=value, or remove it.", n, path)
		if slices.Contains(malformed, n) {
			fix = fmt.Sprintf("Close any open quotes on line %d of %s and allow only comments after closing quotes, or remove the line.",
				n, path)
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: fmt.Sprintf("Line %d of the keys file has no valid assignment", n), Detail: path,
			Fix: fix, Key: fmt.Sprintf("line:%d", n)})
	}
	return out, nil
}

// idle returns 1-based line numbers in .env text that are non-empty, non-comment, and not part of any parsed assignment.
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

// lineOf returns the 0-based line index containing byte offset.
func lineOf(starts []int, offset int) int {
	n, found := slices.BinarySearch(starts, offset)
	if !found {
		n--
	}
	return n
}

// pins validates managed or declaratively pinned keys and values.
func pins(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	pinner, fix := "Managed settings", func(key string) string {
		return "Ask your administrator to fix " + key + " in the managed config.yaml."
	}
	if declarer, ok := cfg.Declarer(); ok {
		pinner, fix = declarer.By+"'s settings", func(key string) string {
			return declared(declarer, "Fix "+key)
		}
	}
	j := judge{cfg: cfg, fix: fix}
	walk(cfg, cfg.Pins(), "", func(key string, value any) {
		section, setting, known := cfg.Setting(key)
		if !known {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: pinner + " define unknown key " + key, Fix: fix(key),
				Key: "stray:" + key})
			return
		}
		out = append(out, j.value(section, setting, key, setting.Title, "", value, reset{})...)
	})
	return out, nil
}

// declared formats remediation instructions for settings managed by a declarative system such as NixOS.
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

// shadowed reports user config values overridden by managed pins and offers to remove the shadowed entries.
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
		fix := "Remove " + key + " from " + where + ", since " + by + " manages it."
		if isDeclared {
			fix = "Remove " + key + " from " + where + ". " + declared(declarer, "Update it")
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Your settings define " + key + ", which is overridden by " + by,
			Detail: where, Key: "held:" + key, Fix: fix,
			Repair: func(context.Context) (string, error) {
				if err := cfg.Drop(global, key); err != nil {
					return "", err
				}
				return "Removed " + key + " from " + where + ".", nil
			}})
	}
	return out, nil
}
