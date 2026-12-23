package provider

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Change describes a removed or renamed provider or account.
type Change struct {
	Provider string
	// Account is the affected account name, or empty when the provider itself changed.
	Account string
	// To is the new name, or empty when the provider or account was removed.
	To string
}

// Follower updates external references (such as session bindings) when a provider or account is removed or renamed.
// Follow returns short summary phrases describing each updated reference (e.g., "2 sessions").
type Follower interface {
	Follow(ctx context.Context, cfg *config.Config, change Change) ([]string, error)
}

// followed returns all registered provider change followers in registration order.
func (r *Registry) followed() []Follower {
	var followers []Follower
	for _, registrant := range r.registrants.All() {
		if follower, ok := registrant.(Follower); ok {
			followers = append(followers, follower)
		}
	}
	return followers
}

// follow propagates a provider or account change to referencing config settings and registered followers, returning phrases for each update.
// The provider or account changed already, so a failure in one place leaves every other to follow: each runs, and every failure is returned
// together.
func (r *Registry) follow(ctx context.Context, cfg *config.Config, change Change) ([]string, error) {
	said, err := references(cfg, change)
	failed := []error{err}
	for _, follower := range r.followed() {
		phrases, err := follower.Follow(ctx, cfg, change)
		said = append(said, phrases...)
		failed = append(failed, err)
	}
	return said, errors.Join(failed...)
}

// references clears or renames config settings and table fields that reference the changed provider or account, skipping the provider's own section.
func references(cfg *config.Config, change Change) ([]string, error) {
	var said []string
	done := map[string]bool{}
	held := file{cfg}
	for _, section := range cfg.Sections() {
		for _, setting := range section.Settings {
			if owner := providerconfig.Owner(setting.Key); owner == change.Provider || owner == change.To && change.To != "" {
				continue
			}
			if setting.Picks != "" {
				changed, err := carry(held, setting, setting.Key, change, done)
				if err != nil {
					return said, err
				}
				if changed {
					said = append(said, setting.Title+" in "+section.Title)
				}
			}
			if setting.Kind() != config.Table || setting.Entry == nil {
				continue
			}
			entries, err := carryEntries(held, setting, change, done)
			if err != nil {
				return said, err
			}
			for _, name := range entries {
				said = append(said, strings.ToLower(setting.Entry.Noun)+" "+name+" in "+setting.Title)
			}
		}
	}
	return said, nil
}

// carry updates a single config value that selects a provider, model, or account according to change, returning whether it changed.
func carry(v held, setting config.Setting, key string, change Change, done map[string]bool) (bool, error) {
	// Settings listing models from specific providers still select a model.
	setting.Picks = providerconfig.Kind(setting.Picks)
	switch setting.Picks {
	case providerconfig.PickProvider, providerconfig.PickModel, providerconfig.PickAccount:
	default:
		// Skip non-provider settings (such as tools or shells) even if their value matches the provider name.
		return false, nil
	}
	value := v.get(key)
	if value == nil || done[key] || v.locked(key) {
		return false, nil
	}
	// Lists and tables store providers or provider-prefixed models, while account settings store individual account names.
	whole := change.Account == ""
	if _, text := value.(string); !text && setting.Picks == providerconfig.PickAccount {
		return false, nil
	}
	if list, ok := value.([]string); ok {
		items := make([]any, len(list))
		for i, item := range list {
			items[i] = item
		}
		value = items
	}
	switch typed := value.(type) {
	case string:
		switch setting.Picks {
		case providerconfig.PickProvider:
			if !whole || typed != change.Provider {
				return false, nil
			}
			// Clears the adjacent model setting when removing its provider.
			if model := modelOf(key); change.To == "" && model != "" && v.get(model) != nil && !v.locked(model) {
				if err := put(v, done, model, ""); err != nil {
					return false, err
				}
			}
			return true, put(v, done, key, change.To)
		case providerconfig.PickModel, providerconfig.PickAccount:
			beside := providerconfig.Beside(key)
			owner := providerconfig.Owner(key)
			if beside != "" {
				owner, _ = v.get(beside).(string)
				if owner == "" && setting.Picks == providerconfig.PickModel && strings.HasSuffix(beside, "."+providerconfig.PickProvider) {
					if alt := strings.TrimSuffix(beside, providerconfig.PickProvider) + "model_provider"; v.get(alt) != nil {
						beside = alt
						owner, _ = v.get(beside).(string)
					}
				}
			}
			if owner != change.Provider {
				return false, nil
			}
			switch {
			case whole && change.To == "":
				if beside != "" {
					if err := put(v, done, beside, ""); err != nil {
						return false, err
					}
				}
				return true, put(v, done, key, "")
			case whole && beside != "":
				return true, put(v, done, beside, change.To)
			case setting.Picks == providerconfig.PickAccount && typed == change.Account:
				return true, put(v, done, key, change.To)
			}
		}
	case []any:
		if !whole {
			return false, nil
		}
		var kept []any
		changed := false
		for _, item := range typed {
			text, _ := item.(string)
			named, rest := text, ""
			if setting.Picks == providerconfig.PickModel {
				named, rest = providerconfig.Split(text, func(id string) bool { return id == change.Provider })
			}
			switch {
			case named != change.Provider:
				kept = append(kept, item)
			case change.To != "" && setting.Picks == providerconfig.PickModel:
				kept, changed = append(kept, providerconfig.Pair(change.To, rest)), true
			case change.To != "":
				kept, changed = append(kept, change.To), true
			default:
				changed = true
			}
		}
		if !changed {
			return false, nil
		}
		if kept == nil {
			kept = []any{}
		}
		done[key] = true
		return true, v.set(key, kept)
	case map[string]any:
		if !whole {
			return false, nil
		}
		// Rename or remove map keys matching the changed provider or a model prefixed with it.
		names := map[string]string{}
		for name := range typed {
			named, rest := name, ""
			if setting.Picks == providerconfig.PickModel {
				named, rest = providerconfig.Split(name, func(id string) bool { return id == change.Provider })
			}
			switch {
			case named != change.Provider:
			case change.To != "" && setting.Picks == providerconfig.PickModel:
				names[name] = providerconfig.Pair(change.To, rest)
			case change.To != "":
				names[name] = change.To
			default:
				names[name] = ""
			}
		}
		if len(names) == 0 {
			return false, nil
		}
		done[key] = true
		return true, v.rename(key, typed, names)
	}
	return false, nil
}

// modelOf returns the adjacent model key for a provider key, or empty if the key does not follow the pattern.
func modelOf(key string) string {
	prefix, last := "", key
	if cut := strings.LastIndex(key, "."); cut >= 0 {
		prefix, last = key[:cut+1], key[cut+1:]
	}
	switch {
	case last == providerconfig.PickProvider, last == providerconfig.PickModel+"_"+providerconfig.PickProvider:
		return prefix + providerconfig.PickModel
	case strings.HasSuffix(last, "_"+providerconfig.PickProvider):
		return prefix + strings.TrimSuffix(last, providerconfig.PickProvider) + providerconfig.PickModel
	}
	return ""
}

// carryEntries updates table entry fields that reference the changed provider or account, dropping entries when their required field is cleared.
// It returns the names of updated entries.
func carryEntries(v held, setting config.Setting, change Change, done map[string]bool) ([]string, error) {
	table, _ := v.get(setting.Key).(map[string]any)
	var changed []string
	for _, name := range slices.Sorted(maps.Keys(table)) {
		if _, ok := table[name].(map[string]any); !ok {
			continue
		}
		// Escape entry names containing dots (such as model IDs) so they form a single key segment.
		entry := setting.Key + "." + config.Escape(name)
		hit, drop := false, false
		for _, field := range setting.Entry.Fields {
			if field.Picks == "" || field.Key == "" {
				continue
			}
			key := entry + "." + field.Key
			before := v.get(key)
			moved, err := carry(v, field, key, change, done)
			if err != nil {
				return changed, err
			}
			hit = hit || moved
			drop = drop || moved && field.Need && before != nil && v.get(key) == nil
		}
		if drop && !v.locked(entry) {
			if err := v.set(entry, nil); err != nil {
				return changed, err
			}
		}
		if hit {
			changed = append(changed, name)
		}
	}
	return changed, nil
}

// put writes a renamed key value or clears it when value is empty.
func put(v held, done map[string]bool, key, value string) error {
	done[key] = true
	if value == "" {
		return v.set(key, nil)
	}
	return v.set(key, value)
}

// held abstracts reading and modifying settings across either config files or session override maps.
type held interface {
	get(key string) any
	set(key string, value any) error
	// rename renames or removes keys in the table at key (an empty target name removes the entry).
	rename(key string, table map[string]any, names map[string]string) error
	locked(key string) bool
}

// file applies changes directly to profile config while respecting admin locks. Cleared keys are stored as null when Remote Config would
// otherwise re-inherit them.
type file struct{ cfg *config.Config }

func (f file) get(key string) any     { return f.cfg.Stored(key) }
func (f file) locked(key string) bool { return f.cfg.Lock(key) != nil }

func (f file) set(key string, value any) error {
	if err := f.cfg.Set(key, value); err != nil || value != nil {
		return err
	}
	return inherited(f.cfg, key)
}

// rename updates table entries in place to preserve entry order, comments, and variable references. Any existing entry at the target name
// is replaced. Dotted names (such as model IDs) cannot be moved by key path, so they are rewritten at the table level after non-dotted entries.
func (f file) rename(key string, table map[string]any, names map[string]string) error {
	var dotted []string
	for _, name := range slices.Sorted(maps.Keys(names)) {
		to := names[name]
		switch {
		case to == "":
			if err := f.cfg.SetNamed(key, nil, name); err != nil {
				return err
			}
			if err := inherited(f.cfg, key+"."+config.Escape(name)); err != nil {
				return err
			}
			continue
		case strings.Contains(name, ".") || strings.Contains(to, "."):
			dotted = append(dotted, name)
			continue
		}
		if _, taken := table[to]; taken {
			if err := f.cfg.SetNamed(key, nil, to); err != nil {
				return err
			}
		}
		if err := f.cfg.Move(key+"."+name, to); err != nil {
			return err
		}
		if err := inherited(f.cfg, key+"."+config.Escape(name)); err != nil {
			return err
		}
	}
	if len(dotted) == 0 {
		return nil
	}
	kept, _ := f.cfg.Stored(key).(map[string]any)
	if kept == nil {
		return nil
	}
	whole := maps.Clone(kept)
	for _, name := range dotted {
		delete(whole, name)
	}
	for _, name := range dotted {
		if entry, ok := kept[name]; ok {
			whole[names[name]] = entry
		}
	}
	var gone []string
	for _, name := range dotted {
		if _, held := whole[name]; !held {
			gone = append(gone, key+"."+config.Escape(name))
		}
	}
	if err := f.cfg.Set(key, whole); err != nil {
		return err
	}
	return inherited(f.cfg, gone...)
}

// layer applies changes to an in-memory session override map, falling back to config for unoverridden keys.
type layer struct {
	cfg    *config.Config
	values map[string]any
}

func (l layer) get(key string) any {
	if value, ok := l.values[key]; ok {
		return value
	}
	return l.cfg.Stored(key)
}

func (l layer) set(key string, value any) error {
	if value == nil {
		delete(l.values, key)
	} else {
		l.values[key] = value
	}
	return nil
}

func (l layer) rename(key string, table map[string]any, names map[string]string) error {
	return l.set(key, renamedKeys(table, names))
}

func (l layer) locked(string) bool { return false }

// tableLayer applies changes to the entries of a table a session override map holds, such as the mixtures a session keeps as they were
// when it began, which carryEntries reads and writes field by field under keys of the form <table>.<entry>.<field>. table is the
// session's own copy, so nothing that still holds the map the session read is changed.
type tableLayer struct {
	key   string
	table map[string]any
}

// field finds the entry a key of t names, and the field of it the key names, empty for the entry itself.
func (t tableLayer) field(key string) (string, string, bool) {
	for name := range t.table {
		prefix := t.key + "." + config.Escape(name)
		if key == prefix {
			return name, "", true
		}
		if field, ok := strings.CutPrefix(key, prefix+"."); ok {
			return name, field, true
		}
	}
	return "", "", false
}

func (t tableLayer) get(key string) any {
	if key == t.key {
		return t.table
	}
	name, field, ok := t.field(key)
	if !ok {
		return nil
	}
	if field == "" {
		return t.table[name]
	}
	entry, _ := t.table[name].(map[string]any)
	return entry[field]
}

func (t tableLayer) set(key string, value any) error {
	name, field, ok := t.field(key)
	switch {
	case !ok:
		return nil
	case field == "" && value == nil:
		delete(t.table, name)
		return nil
	case field == "":
		t.table[name] = value
		return nil
	}
	entry, _ := t.table[name].(map[string]any)
	if entry == nil {
		return nil
	}
	if value == nil {
		delete(entry, field)
	} else {
		entry[field] = value
	}
	return nil
}

func (t tableLayer) rename(key string, table map[string]any, names map[string]string) error {
	return t.set(key, renamedKeys(table, names))
}

func (t tableLayer) locked(string) bool { return false }

// renamedKeys returns a copy of table with its keys renamed by names, a key renamed to nothing left out.
func renamedKeys(table map[string]any, names map[string]string) map[string]any {
	whole := maps.Clone(table)
	for name := range names {
		delete(whole, name)
	}
	for name, to := range names {
		if to != "" {
			whole[to] = table[name]
		}
	}
	return whole
}

// Carry returns a copy of session override values with provider or account changes applied, and reports whether anything changed. A
// table among them, such as the mixtures a session keeps as they were when it began, has each entry's fields followed as the profile's
// own table is (carryEntries), an entry whose required field the change clears left out.
func Carry(cfg *config.Config, values map[string]any, change Change) (map[string]any, bool) {
	out := maps.Clone(values)
	if out == nil {
		return nil, false
	}
	changed := false
	own := providerconfig.Key + "." + change.Provider + "."
	for _, key := range slices.Sorted(maps.Keys(values)) {
		rest, ok := strings.CutPrefix(key, own)
		if !ok {
			continue
		}
		account := providerconfig.Accounts + "." + change.Account + "."
		switch {
		case change.Account == "" && change.To == "":
			delete(out, key)
		case change.Account == "":
			delete(out, key)
			out[providerconfig.Key+"."+change.To+"."+rest] = values[key]
		case rest == providerconfig.Account && values[key] == change.Account && change.To == "":
			delete(out, key)
		case rest == providerconfig.Account && values[key] == change.Account:
			out[key] = change.To
		case strings.HasPrefix(rest, account) && change.To == "":
			delete(out, key)
		case strings.HasPrefix(rest, account):
			delete(out, key)
			out[own+providerconfig.Accounts+"."+change.To+"."+strings.TrimPrefix(rest, account)] = values[key]
		default:
			continue
		}
		changed = true
	}
	session := layer{cfg: cfg, values: out}
	done := map[string]bool{}
	for _, key := range slices.Sorted(maps.Keys(out)) {
		if providerconfig.Owner(key) != "" {
			continue
		}
		if _, setting, known := cfg.Setting(key); known && setting.Picks != "" {
			if moved, _ := carry(session, setting, key, change, done); moved {
				changed = true
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(out)) {
		_, setting, known := cfg.Setting(key)
		table, ok := out[key].(map[string]any)
		if !known || !ok || setting.Kind() != config.Table || setting.Entry == nil {
			continue
		}
		// carryEntries reads and writes the table by the setting's own key, whatever key the session's map holds it under.
		own := tableLayer{key: setting.Key, table: make(map[string]any, len(table))}
		for name, entry := range table {
			if fields, ok := entry.(map[string]any); ok {
				entry = maps.Clone(fields)
			}
			own.table[name] = entry
		}
		if moved, _ := carryEntries(own, setting, change, done); len(moved) > 0 {
			out[key], changed = own.table, true
		}
	}
	return out, changed
}

// Cleared formats a sentence listing the locations that had a removed provider or account cleared, or empty when nothing changed.
func Cleared(phrases []string) string {
	if len(phrases) == 0 {
		return ""
	}
	return "Cleared from " + strs.And(phrases) + "."
}
