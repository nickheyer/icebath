package config

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"math/big"
	"slices"
	"strings"
)

// Write planning compares user-submitted values against masked/effective listings and the underlying settings file
// so unchanged fields stay untouched (preserving references and formatting) and only changed keys are written.

// Masked redacts secret fields in value while preserving single variable references verbatim.
// Nested table entries and list records are traversed according to setting.Entry at any depth.
func Masked(setting Setting, value any) any {
	return masked(setting, value, false)
}

// masked applies secret masking recursively to value, masking unconditionally when secret is true.
func masked(setting Setting, value any, secret bool) any {
	if secret || setting.Secret {
		return hidden(value)
	}
	switch held := value.(type) {
	case map[string]any:
		if setting.Kind() != Table {
			break
		}
		out := make(map[string]any, len(held))
		for name, entry := range held {
			out[name] = maskedEntry(setting.Entry, entry)
		}
		return out
	case []any:
		if setting.Kind() != List {
			break
		}
		out := make([]any, len(held))
		for i, record := range held {
			out[i] = maskedEntry(setting.Entry, record)
		}
		return out
	}
	return value
}

// maskedEntry applies field-level secret masking to a table entry or list record, leaving undeclared fields untouched.
func maskedEntry(entry *Entry, value any) any {
	if field, one := entry.single(); one {
		return masked(field, value, false)
	}
	group, ok := value.(map[string]any)
	if !ok || entry == nil {
		return value
	}
	out := make(map[string]any, len(group))
	for name, item := range group {
		switch part, grouped, declared := entry.Declared(name); {
		case !declared:
			out[name] = item
		case grouped:
			out[name] = maskedEntry(part.Entry, item)
		default:
			out[name] = masked(part, item, false)
		}
	}
	return out
}

// hidden returns Hidden for non-empty secret values unless value is a single variable reference.
func hidden(value any) any {
	if text, ok := value.(string); ok && Reference(text) {
		return text
	}
	if filled(value) {
		return Hidden
	}
	return value
}

// filled reports whether value is non-nil and non-empty.
func filled(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case string:
		return v != ""
	case []any:
		return len(v) > 0
	case []string:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	}
	return true
}

// Secretive reports whether setting or any nested entry/group field is marked Secret.
func Secretive(setting Setting) bool {
	return setting.Secret || setting.Entry != nil && slices.ContainsFunc(setting.Entry.Fields, Secretive)
}

// Listed returns the unexpanded stored value of setting with secrets masked.
func (c *Config) Listed(setting Setting) any {
	return Masked(setting, c.Written(setting.Key))
}

// heldOf returns the stored value for setting from its owning file or remote layer, or nil if unset.
func (c *Config) heldOf(setting Setting) any {
	return Dig(c.Held(c.Global(setting.Key)), setting.Key)
}

// Restored replaces Hidden mask placeholders in sent (at setting or optional sub-path) with stored secrets from the active layer.
// It pairs renamed table entries (one added and one removed) so preserved secrets carry over, and returns false when sent is an unset
// mask.
func (c *Config) Restored(setting Setting, path string, sent any) (any, bool) {
	if !Secretive(setting) {
		return sent, true
	}
	// Whole-setting secrets are either preserved (when masked) or replaced verbatim.
	if setting.Secret && path == "" {
		return sent, sent != Hidden
	}
	at := restore{setting: setting, shown: c.Listed(setting), held: c.heldOf(setting)}
	if path != "" {
		// An entry name that holds a dot is written "\." in path, and stays one segment.
		for _, name := range splitKey(path) {
			next, declared := at.step(name)
			if !declared {
				return sent, true
			}
			at = next
		}
	}
	switch {
	case at.secret() && sent == Hidden:
		// Restore the existing secret value from the underlying file (carrying across renames if needed).
		return at.held, at.held != nil && at.held != Hidden
	case at.secret():
		return sent, true
	case at.entry:
		return entryRestored(at.setting, sent, at.shown, at.held)
	}
	return valueRestored(at.setting, sent, at.shown, at.held)
}

// restore tracks a location inside a setting value during secret restoration, pairing masked display values with stored values.
type restore struct {
	setting       Setting
	entry, inside bool
	shown, held   any
}

// secret reports whether the current restore node is entirely secret.
func (p restore) secret() bool {
	return p.inside || !p.entry && p.setting.Secret
}

// step advances into child field, group, table entry, or secret sub-map by name, and returns false if undeclared.
func (p restore) step(name string) (restore, bool) {
	switch {
	case p.secret():
		shown, _ := p.shown.(map[string]any)
		held, _ := p.held.(map[string]any)
		return restore{setting: p.setting, inside: true, shown: shown[name], held: held[name]}, true
	case p.entry:
		part, grouped, ok := p.setting.Entry.Declared(name)
		if !ok {
			return restore{}, false
		}
		next := restore{setting: part, entry: grouped}
		next.shown, _ = fieldIn(p.shown, part.Key)
		next.held, _ = fieldIn(p.held, part.Key)
		return next, true
	case p.setting.Kind() == Table:
		caseless := p.setting.Entry != nil && p.setting.Entry.IgnoreCase
		next := restore{setting: p.setting, entry: true, shown: entryIn(p.shown, name, caseless), held: entryIn(p.held, name, caseless)}
		// Single-field entries resolve directly to that scalar field.
		if field, one := p.setting.Entry.single(); one {
			next.setting, next.entry = field, false
		}
		return next, true
	}
	return restore{}, false
}

// valueRestored replaces Hidden placeholders in sent from held, dropping unset masked secrets.
func valueRestored(setting Setting, sent, shown, held any) (any, bool) {
	if setting.Secret {
		if sent != Hidden {
			return sent, true
		}
		return held, held != nil && held != Hidden
	}
	if !Secretive(setting) {
		return sent, true
	}
	switch v := sent.(type) {
	case map[string]any:
		if setting.Kind() == Table {
			return tableRestored(setting, v, shown, held), true
		}
	case []any:
		if setting.Kind() == List {
			return recordsRestored(setting, v, shown, held), true
		}
	}
	return sent, true
}

// tableRestored restores masked secrets across table entries, pairing renamed entries when one entry was added and one removed.
func tableRestored(table Setting, sent map[string]any, shown, held any) map[string]any {
	shownEntries, _ := shown.(map[string]any)
	heldEntries, _ := held.(map[string]any)
	caseless := table.Entry != nil && table.Entry.IgnoreCase
	from := pairs(sent, shownEntries, heldEntries, caseless)
	out := make(map[string]any, len(sent))
	for name, entry := range sent {
		shownEntry, heldEntry := entryIn(shownEntries, name, caseless), any(nil)
		if have, ok := from[name]; ok {
			shownEntry, heldEntry = shownEntries[have], heldEntries[have]
		}
		if value, keep := entryRestored(table, entry, shownEntry, heldEntry); keep {
			out[name] = value
		}
	}
	return out
}

// pairs maps sent table entry keys to existing stored keys, inferring a single 1:1 rename when one unlisted key is added and one stored key removed.
func pairs(sent, shown, held map[string]any, caseless bool) map[string]string {
	from := make(map[string]string, len(sent))
	answered := make(map[string]bool, len(held))
	var added []string
	for _, name := range slices.Sorted(maps.Keys(sent)) {
		if have, ok := entryNamed(held, name, caseless); ok && !answered[have] {
			from[name], answered[have] = have, true
		} else if _, listed := entryNamed(shown, name, caseless); !listed {
			added = append(added, name)
		}
	}
	var left []string
	for name := range held {
		if !answered[name] {
			left = append(left, name)
		}
	}
	if len(added) == 1 && len(left) == 1 {
		from[added[0]] = left[0]
	}
	return from
}

// recordsRestored restores masked secrets across list records paired by content and index.
func recordsRestored(list Setting, sent []any, shown, held any) []any {
	shownRecords, _ := shown.([]any)
	heldRecords, _ := held.([]any)
	places := recordPlaces(sent, shownRecords, len(heldRecords))
	out := make([]any, 0, len(sent))
	for i, record := range sent {
		var shownRecord, heldRecord any
		if at := places[i]; at >= 0 {
			heldRecord = heldRecords[at]
			if at < len(shownRecords) {
				shownRecord = shownRecords[at]
			}
		}
		if value, keep := entryRestored(list, record, shownRecord, heldRecord); keep {
			out = append(out, value)
		}
	}
	return out
}

// recordPlaces matches sent list elements to stored element indices (same index first, unique content match second, same-length positional fallback last).
func recordPlaces(sent, shown []any, held int) []int {
	places := make([]int, len(sent))
	taken := make([]bool, held)
	listed := func(i, at int) bool { return at < held && at < len(shown) && !taken[at] && equal(sent[i], shown[at]) }
	for i := range sent {
		places[i] = -1
		if listed(i, i) {
			places[i], taken[i] = i, true
		}
	}
	for i := range sent {
		if places[i] >= 0 {
			continue
		}
		found := -1
		for at := range held {
			if listed(i, at) {
				if found >= 0 {
					found = -1
					break
				}
				found = at
			}
		}
		if found >= 0 {
			places[i], taken[found] = found, true
		}
	}
	if len(sent) == held {
		for i := range sent {
			if places[i] < 0 && !taken[i] {
				places[i], taken[i] = i, true
			}
		}
	}
	return places
}

// entryRestored restores masked secrets across a table entry, list record, or field group, and returns false if a sole-field secret is
// an unset mask.
func entryRestored(table Setting, sent, shown, held any) (any, bool) {
	if field, one := table.Entry.single(); one {
		return valueRestored(field, sent, shown, held)
	}
	group, ok := sent.(map[string]any)
	if !ok || table.Entry == nil {
		return sent, true
	}
	out := make(map[string]any, len(group))
	for name, item := range group {
		part, grouped, declared := table.Entry.Declared(name)
		if !declared {
			out[name] = item
			continue
		}
		shownItem, _ := fieldIn(shown, part.Key)
		heldItem, _ := fieldIn(held, part.Key)
		value, keep := any(nil), false
		if grouped {
			value, keep = entryRestored(part, item, shownItem, heldItem)
		} else {
			value, keep = valueRestored(part, item, shownItem, heldItem)
		}
		if keep {
			out[name] = value
		}
	}
	return out, true
}

// entryNamed resolves name in entries, supporting case-insensitive matching when caseless is true.
func entryNamed(entries map[string]any, name string, caseless bool) (string, bool) {
	if _, ok := entries[name]; ok {
		return name, true
	}
	if caseless {
		for _, have := range slices.Sorted(maps.Keys(entries)) {
			if strings.EqualFold(have, name) {
				return have, true
			}
		}
	}
	return "", false
}

// entryIn returns the entry map value for name in value, or nil if missing.
func entryIn(value any, name string, caseless bool) any {
	entries, _ := value.(map[string]any)
	if have, ok := entryNamed(entries, name, caseless); ok {
		return entries[have]
	}
	return nil
}

// fieldIn retrieves a field or group value from an entry map case-insensitively.
func fieldIn(entry any, key string) (any, bool) {
	group, _ := entry.(map[string]any)
	if value, ok := group[key]; ok {
		return value, true
	}
	for _, name := range slices.Sorted(maps.Keys(group)) {
		if strings.EqualFold(name, key) {
			return group[name], true
		}
	}
	return nil, false
}

// equal compares config values structurally, normalizing numeric types and []string vs []any slices.
func equal(a, b any) bool {
	if x, ok := numberOf(a); ok {
		y, ok := numberOf(b)
		return ok && x.Cmp(y) == 0
	}
	switch x := a.(type) {
	case nil:
		return b == nil
	case string:
		y, ok := b.(string)
		return ok && x == y
	case bool:
		y, ok := b.(bool)
		return ok && x == y
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for name, item := range x {
			other, there := y[name]
			if !there || !equal(item, other) {
				return false
			}
		}
		return true
	}
	x, ok := itemsOf(a)
	y, both := itemsOf(b)
	if !ok || !both || len(x) != len(y) {
		return false
	}
	for i := range x {
		if !equal(x[i], y[i]) {
			return false
		}
	}
	return true
}

// Equal compares two config values structurally.
func Equal(a, b any) bool {
	return equal(a, b)
}

// numberOf converts integer or finite float values to *big.Float for exact numeric comparison.
func numberOf(value any) (*big.Float, bool) {
	switch v := value.(type) {
	case int:
		return new(big.Float).SetInt64(int64(v)), true
	case int64:
		return new(big.Float).SetInt64(v), true
	case uint64:
		return new(big.Float).SetUint64(v), true
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, false
		}
		return new(big.Float).SetFloat64(v), true
	}
	return nil, false
}

// itemsOf converts []any or []string to []any, returning false for other types.
func itemsOf(value any) ([]any, bool) {
	switch v := value.(type) {
	case []any:
		return v, true
	case []string:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = item
		}
		return out, true
	}
	return nil, false
}

// change represents a single write or in-place rename operation within a Plan.
type change struct {
	key   string
	value any
	to    string
	// Set for renames inferred from whole-table edits. When Guard.Rename rejects one, the write keeps the entry under its new name and
	// deletes the old key instead.
	inferred bool
	kept     any
	keep     bool
}

// reach tracks a node along a plan traversal with its listed display value and underlying stored value.
type reach struct {
	setting Setting
	// True for a table entry, list record, or field group rather than a top-level setting.
	entry bool
	// True for undeclared map entries beyond schema definitions.
	free bool
	// Stored entry key when an IgnoreCase table entry is recased by the write.
	respelled   string
	shown, held any
	// Whether shown and held had explicit values at this node.
	listed, filed bool
}

// step advances r into child key name according to entry, table, or free-map schema rules.
func (r reach) step(name string) reach {
	switch {
	case r.free:
	case r.entry:
		if part, grouped, ok := r.setting.Entry.Declared(name); ok {
			next := reach{setting: part, entry: grouped}
			next.shown, next.listed = fieldIn(r.shown, part.Key)
			next.held, next.filed = fieldIn(r.held, part.Key)
			next.filed = next.filed && next.held != nil
			return next
		}
	case r.setting.Kind() == Table:
		caseless := r.setting.Entry != nil && r.setting.Entry.IgnoreCase
		shown, _ := r.shown.(map[string]any)
		held, _ := r.held.(map[string]any)
		next := reach{setting: r.setting, entry: true}
		if have, ok := entryNamed(shown, name, caseless); ok {
			next.shown, next.listed = shown[have], true
		}
		if have, ok := entryNamed(held, name, caseless); ok {
			next.held, next.filed = held[have], held[have] != nil
			if have != name {
				next.respelled = have
			}
		}
		return next.single()
	}
	shown, _ := r.shown.(map[string]any)
	held, _ := r.held.(map[string]any)
	next := reach{free: true}
	next.shown, next.listed = shown[name]
	next.held, next.filed = held[name]
	next.filed = next.filed && next.held != nil
	return next
}

// single collapses a single-field table or list entry into that sole field.
func (r reach) single() reach {
	if field, one := r.setting.Entry.single(); r.entry && one {
		r.setting, r.entry = field, false
	}
	return r
}

// composed merges sent with stored values, keeping stored values (and variable references) wherever sent matches the listing
// and omitting masked secrets without a stored backing value.
func composed(r reach, sent any) (any, bool) {
	if r.listed && equal(sent, r.shown) {
		return r.held, r.filed
	}
	switch {
	case r.free:
		return sent, true
	case r.entry:
		return composedEntry(r, sent)
	case r.setting.Secret:
		if sent != Hidden {
			return sent, true
		}
		return r.held, r.filed && r.held != Hidden
	}
	switch v := sent.(type) {
	case map[string]any:
		if r.setting.Kind() == Table {
			return composedTable(r, v), true
		}
	case []any:
		if r.setting.Kind() == List {
			return composedList(r, v), true
		}
	}
	return sent, true
}

// composedEntry composes a table entry, list record, or field group, dropping new entries that end up empty solely from dropped unset masks.
func composedEntry(r reach, sent any) (any, bool) {
	group, ok := sent.(map[string]any)
	if !ok {
		return sent, true
	}
	out := make(map[string]any, len(group))
	for name, item := range group {
		if value, keep := composed(r.step(name), item); keep {
			out[name] = value
		}
	}
	return out, len(out) > 0 || len(group) == 0 || r.filed
}

// composedTable composes table entries, pairing renamed entries before matching stored values.
func composedTable(r reach, sent map[string]any) map[string]any {
	shown, _ := r.shown.(map[string]any)
	held, _ := r.held.(map[string]any)
	from := pairs(sent, shown, held, r.setting.Entry != nil && r.setting.Entry.IgnoreCase)
	out := make(map[string]any, len(sent))
	for name, entry := range sent {
		at := r.step(name)
		if have, ok := from[name]; ok {
			at = r.step(have)
		}
		if value, keep := composed(at, entry); keep {
			out[name] = value
		}
	}
	return out
}

// composedList composes list records paired via recordPlaces.
func composedList(r reach, sent []any) []any {
	shown, _ := itemsOf(r.shown)
	held, _ := itemsOf(r.held)
	places := recordPlaces(sent, shown, len(held))
	out := make([]any, 0, len(sent))
	for i, item := range sent {
		at := reach{setting: r.setting, entry: true}
		if p := places[i]; p >= 0 {
			at.held, at.filed = held[p], held[p] != nil
			if p < len(shown) {
				at.shown, at.listed = shown[p], true
			}
		}
		if value, keep := composed(at.single(), item); keep {
			out = append(out, value)
		}
	}
	return out
}

// textsKept preserves stored unexpanded text (including variable references) for unchanged list elements while using located paths for edits.
func textsKept(r reach, texts, located []string) []any {
	sent := make([]any, len(texts))
	for i, text := range texts {
		sent[i] = text
	}
	shown, _ := itemsOf(r.shown)
	held, _ := itemsOf(r.held)
	places := recordPlaces(sent, shown, len(held))
	out := make([]any, len(texts))
	for i := range texts {
		out[i] = sent[i]
		if i < len(located) {
			out[i] = located[i]
		}
		if p := places[i]; p >= 0 && p < len(shown) && equal(sent[i], shown[p]) {
			out[i] = held[p]
		}
	}
	return out
}

// edits diffs sent against listed and stored values into minimal per-key writes and renames, skipping unchanged branches
// and recasing IgnoreCase table entries before updating their contents.
func edits(r reach, key string, sent any) []change {
	var out []change
	if r.respelled != "" {
		head := key[:strings.LastIndex(key, ".")+1]
		out = append(out, change{key: head + r.respelled, to: key[len(head):]})
		r.respelled = ""
	}
	if r.listed && equal(sent, r.shown) {
		return out
	}
	group, grouped := sent.(map[string]any)
	held, holds := r.held.(map[string]any)
	if grouped && holds && r.filed {
		switch {
		case r.entry:
			if parts, ok := entryEdits(r, key, group, held); ok {
				return append(out, parts...)
			}
		case r.free || !r.setting.Secret && r.setting.Kind() == Table:
			// Diff undeclared maps key by key with exact key matching.
			if parts, ok := tableEdits(r, key, group, held); ok {
				return append(out, parts...)
			}
		}
	}
	value, keep := composed(r, sent)
	if !keep {
		return out
	}
	return append(out, change{key: key, value: value})
}

// tableEdits diffs table entries into renames, per-entry updates, and removals, and returns false if any entry name is invalid as a key
// segment.
func tableEdits(r reach, key string, sent, held map[string]any) ([]change, bool) {
	shown, _ := r.shown.(map[string]any)
	caseless := r.setting.Entry != nil && r.setting.Entry.IgnoreCase
	from := pairs(sent, shown, held, caseless)
	answered := make(map[string]bool, len(held))
	var out []change
	var names []string
	for _, name := range slices.Sorted(maps.Keys(sent)) {
		have, paired := from[name]
		if paired {
			answered[have] = true
		}
		at := r.step(name)
		if paired && have != name {
			// Recase or rename the stored entry to the target spelling before applying edits.
			at = r.step(have)
			at.respelled = have
			names = append(names, have)
		}
		part := edits(at, key+"."+name, sent[name])
		if paired && have != name && !(caseless && strings.EqualFold(have, name)) && len(part) > 0 && part[0].to != "" {
			// Mark inferred renames (distinct names) with a write+delete fallback if Guard.Rename rejects them.
			part[0].inferred = true
			part[0].kept, part[0].keep = composed(r.step(have), sent[name])
		}
		if len(part) > 0 {
			out, names = append(out, part...), append(names, name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(held)) {
		if !answered[name] {
			out, names = append(out, change{key: key + "." + name}), append(names, name)
		}
	}
	return out, keyed(names)
}

// entryEdits diffs fields, groups, and free keys inside an entry, and returns false if any key segment is invalid.
func entryEdits(r reach, key string, sent, held map[string]any) ([]change, bool) {
	answered := make(map[string]bool, len(sent))
	var out []change
	var names []string
	for _, name := range slices.Sorted(maps.Keys(sent)) {
		at := r.step(name)
		// Write declared fields and groups under their canonical keys.
		part := name
		if !at.free {
			part = at.setting.Key
		}
		answered[part] = true
		if changed := edits(at, key+"."+part, sent[name]); len(changed) > 0 {
			out, names = append(out, changed...), append(names, part)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(held)) {
		if !answered[name] && !answeredFold(answered, name, r) {
			out, names = append(out, change{key: key + "." + name}), append(names, name)
		}
	}
	return out, keyed(names)
}

// answeredFold reports whether name matches a declared field or group key already present in answered.
func answeredFold(answered map[string]bool, name string, r reach) bool {
	part, _, ok := r.setting.Entry.Declared(name)
	return ok && answered[part.Key]
}

// keyed reports whether every name is valid as a key path segment.
func keyed(names []string) bool {
	return !slices.ContainsFunc(names, func(name string) bool { return KeyName(name) != nil })
}

// replacedIn clones r.shown and replaces the nested field or entry along names with part (or deletes it if part is nil).
func replacedIn(r reach, names []string, part any) any {
	shown, _ := r.shown.(map[string]any)
	out := make(map[string]any, len(shown)+1)
	maps.Copy(out, shown)
	name := names[0]
	switch {
	case r.free:
	case r.entry:
		if declared, _, ok := r.setting.Entry.Declared(name); ok {
			for have := range out {
				if strings.EqualFold(have, declared.Key) {
					delete(out, have)
				}
			}
			name = declared.Key
		}
	case r.setting.Kind() == Table:
		if have, ok := entryNamed(out, name, r.setting.Entry != nil && r.setting.Entry.IgnoreCase); ok {
			delete(out, have)
		}
	}
	switch {
	case len(names) > 1:
		out[name] = replacedIn(r.step(names[0]), names[1:], part)
	case part != nil:
		out[name] = part
	}
	return out
}

// Plan represents a checked batch of minimal writes and renames to apply atomically.
type Plan struct {
	config  *Config
	key     string
	kept    any
	changes []change
}

// Plan diffs a write (whole setting or nested path) against listed and stored values into minimal per-key edits and renames
// so unchanged fields, secrets, and references stay untouched in the backing file.
func (c *Config) Plan(whole Setting, inside, key string, sent, checked, kept any) *Plan {
	return &Plan{config: c, key: key, kept: kept, changes: c.planned(whole, inside, key, sent, checked, kept)}
}

func (c *Config) planned(whole Setting, inside, key string, sent, checked, kept any) []change {
	all := []change{{key: key, value: kept}}
	if whole.Secret || inside == "" && whole.Kind() != Table && whole.Kind() != List {
		return all
	}
	top := reach{setting: whole, listed: true, shown: c.Listed(whole), held: c.heldOf(whole)}
	inFile := top.held != nil
	if !inFile {
		top.held = whole.DefaultValue()
	}
	top.filed = top.held != nil
	r := top
	if inside != "" {
		// An entry name that holds a dot is written "\." in inside, and stays one segment.
		for _, name := range splitKey(inside) {
			r = r.step(name)
		}
	}
	if sent != nil && r.listed && r.respelled == "" && equal(sent, r.shown) {
		return nil
	}
	// Select the storage-ready form for the target node (kept for scalars, textsKept for text lists, sent otherwise).
	part, fixed := sent, false
	if !r.entry && !r.free {
		switch r.setting.Kind() {
		case Table:
		case List:
			if texts, ok := checked.([]string); ok && !r.setting.Secret {
				located, _ := kept.([]string)
				part, fixed = textsKept(r, texts, located), true
			}
		default:
			part, fixed = kept, true
		}
	}
	// Materialize the default-backed table when editing inside a table that has default entries without a stored value yet.
	if !inFile && inside != "" && filled(whole.DefaultValue()) {
		value, keep := composed(top, replacedIn(top, splitKey(inside), part))
		if !keep {
			return nil
		}
		return []change{{key: whole.Key, value: value}}
	}
	// Recase the stored IgnoreCase entry before writing child values.
	var respell []change
	if r.respelled != "" && inFile {
		head := key[:strings.LastIndex(key, ".")+1]
		respell, r.respelled = []change{{key: head + r.respelled, to: key[len(head):]}}, ""
	}
	if sent == nil {
		return []change{{key: key, value: part}}
	}
	if fixed {
		return append(respell, change{key: key, value: part})
	}
	if inFile {
		return append(respell, edits(r, key, sent)...)
	}
	value, keep := composed(r, sent)
	if !keep {
		return nil
	}
	return []change{{key: key, value: value}}
}

// Empty reports whether the plan produces no changes.
func (p *Plan) Empty() bool {
	return len(p.changes) == 0
}

// Refusal says why Keep would refuse the plan, keeping nothing: user settings ignored for this run, a lock or a pin on a key it changes
// or renames into, or a guard that refuses the whole value or one of its writes. It is nil for a plan that changes nothing.
func (p *Plan) Refusal() error {
	if p == nil || len(p.changes) == 0 {
		return nil
	}
	if p.config.Ignored() {
		return &IgnoredError{}
	}
	if err := p.unlocked(); err != nil {
		return err
	}
	return p.refused(p.config)
}

// Keep applies the plan atomically through guards and locks (renames first, then updates, then removals) and rolls back on failure.
func (p *Plan) Keep() error {
	if len(p.changes) == 1 && p.changes[0].to == "" && p.changes[0].key == p.key && equal(p.changes[0].value, p.kept) {
		c, end := p.config.together()
		defer end()
		return c.Change(p.key, p.kept)
	}
	return kept(false, p)
}

// Own applies the plan directly from a guard callback after validating locks, bypassing guards.
func (p *Plan) Own() error {
	return kept(true, p)
}

// KeepAll validates and commits multiple plans as a single atomic transaction, rolling back completed writes if any fails.
func KeepAll(plans ...*Plan) error {
	return kept(false, plans...)
}

// renamedTo returns the target key path after a rename change.
func renamedTo(each change) string {
	return each.key[:strings.LastIndex(each.key, ".")+1] + each.to
}

// kept validates and executes live plans under shared batch locks, skipping guards when own is true.
func kept(own bool, plans ...*Plan) error {
	var live []*Plan
	for _, p := range plans {
		if p != nil && len(p.changes) > 0 {
			live = append(live, p)
		}
	}
	if len(live) == 0 {
		return nil
	}
	// Share one batch across all plans so cross-file writes stay serialized.
	first, end := live[0].config.together()
	defer end()
	configs := make([]*Config, len(live))
	for i, p := range live {
		configs[i] = first
		if p.config != live[0].config {
			joined := *p.config
			joined.batch = first.batch
			configs[i] = &joined
		}
	}
	if first.Ignored() {
		return &IgnoredError{}
	}
	for i, p := range live {
		if err := p.unlocked(); err != nil {
			return err
		}
		if !own {
			if err := p.refused(configs[i]); err != nil {
				return err
			}
		}
	}
	// Acquire file locks in sorted path order to prevent deadlocks across plans.
	held := map[string]func() (func(), error){}
	for i, p := range live {
		c := configs[i]
		for _, key := range p.written() {
			store, err := c.store(key)
			if err != nil {
				continue
			}
			if f := fileOf(store); f != nil {
				held[f.path] = func() (func(), error) { return c.holding(store) }
			}
		}
	}
	for _, path := range slices.Sorted(maps.Keys(held)) {
		if _, err := held[path](); err != nil {
			return err
		}
	}
	m := &making{own: own, alone: map[*remoteLayer]bool{}}
	for i, p := range live {
		for _, each := range p.changes {
			if r, alone := m.route(configs[i], each.key, each.to != ""); r != nil && alone {
				m.alone[r] = true
			}
		}
	}
	for i, p := range live {
		if err := m.plan(configs[i], p); err != nil {
			return m.undo(err)
		}
	}
	if err := m.send(); err != nil {
		return m.undo(err)
	}
	return nil
}

// refused validates the full plan value and each individual write against registered guards (using pre-rename entry keys for child writes).
func (p *Plan) refused(c *Config) error {
	if err := c.Refused(p.key, p.kept); err != nil {
		return err
	}
	renamed := map[string]string{}
	for _, each := range p.changes {
		if each.to != "" {
			renamed[renamedTo(each)] = each.key
		}
	}
	for _, each := range p.changes {
		if each.to != "" {
			continue
		}
		key := each.key
		for named, was := range renamed {
			if rest, inside := strings.CutPrefix(key, named); inside && (rest == "" || rest[0] == '.') {
				key = was + rest
			}
		}
		if err := c.Refused(key, each.value); err != nil {
			return err
		}
	}
	return nil
}

// making tracks in-flight writes for rollback and batches Remote Config plane writes for atomic commit.
type making struct {
	own bool
	// Remote layers written immediately rather than batched (due to custom guards or session layers).
	alone map[*remoteLayer]bool
	done  []undone
	plane []planeGroup
	// Committed plane groups along with their inverse rollback writes.
	sent []planeGroup
}

// undone captures the original stored value or rename target to revert a completed write.
type undone struct {
	config *Config
	key    string
	held   any
	there  bool
	to     string
}

// planeGroup batches writes targeting one profile's Remote Config layer.
type planeGroup struct {
	layer  *remoteLayer
	writes []planeWrite
}

// route returns the Remote Config layer for key (or nil for files) and whether the write executes immediately rather than in the plane batch.
func (m *making) route(c *Config, key string, rename bool) (*remoteLayer, bool) {
	store, err := c.store(key)
	if err != nil {
		return nil, false
	}
	r, ok := store.(*remoteLayer)
	if !ok {
		return nil, false
	}
	if _, decided := c.layered(key); decided {
		return r, true
	}
	if !m.own {
		if guard, owned := c.guard(c.Key(key)); owned && (rename && guard.Rename != nil || !rename && (guard.Write != nil || guard.Noted != nil)) {
			return r, true
		}
	}
	return r, false
}

// joins returns the batched plane layer for key, or nil if the write executes immediately.
func (m *making) joins(c *Config, key string, rename bool) *remoteLayer {
	r, alone := m.route(c, key, rename)
	if r == nil || alone || m.alone[r] {
		return nil
	}
	return r
}

// plan executes a single Plan's writes in order, falling back to write+delete if an inferred rename fails Guard.Rename.
func (m *making) plan(c *Config, p *Plan) error {
	// Track entries where an inferred rename fell back to whole-entry write+delete.
	whole := map[string]bool{}
	var gone []string
	err := p.made(func(each change) error {
		for key := range whole {
			if rest, inside := strings.CutPrefix(each.key, key); inside && (rest == "" || rest[0] == '.') {
				return nil
			}
		}
		if each.to == "" {
			return m.set(c, each.key, each.value)
		}
		err := m.rename(c, each.key, each.to)
		if err == nil || !each.inferred || m.own {
			return err
		}
		target := renamedTo(each)
		if each.keep {
			if err := m.set(c, target, each.kept); err != nil {
				return err
			}
		}
		whole[target], gone = true, append(gone, each.key)
		return nil
	})
	if err != nil {
		return err
	}
	for _, key := range gone {
		if err := m.set(c, key, nil); err != nil {
			return err
		}
	}
	return nil
}

// set writes or removes key immediately (via guards or directly) or appends it to the pending Remote Config plane batch.
func (m *making) set(c *Config, key string, value any) error {
	if r := m.joins(c, key, false); r != nil {
		if !m.own {
			key = c.Key(key)
		}
		if err := c.refusal(key, value); err != nil {
			return err
		}
		m.join(r, planeWrite{key: c.planner().path(key), value: value})
		return nil
	}
	held, there := c.heldAt(key)
	var err error
	if m.own {
		err = c.Set(key, value)
	} else {
		err = c.Change(key, value)
	}
	if err != nil {
		return err
	}
	m.done = append(m.done, undone{config: c, key: key, held: held, there: there})
	return nil
}

// rename renames key to to immediately (via guards or directly) or appends it to the pending Remote Config plane batch.
func (m *making) rename(c *Config, key, to string) error {
	if r := m.joins(c, key, true); r != nil {
		if !m.own {
			key = c.Key(key)
			if err := KeyName(to); err != nil {
				return err
			}
			if guard, ok := c.guard(key); ok && guard.Check != nil {
				if err := guard.Check(c, key[:strings.LastIndex(key, ".")+1]+to, c.Raw(key)); err != nil {
					return err
				}
			}
		}
		if err := c.movable(key, to); err != nil {
			return err
		}
		m.join(r, planeWrite{key: c.planner().path(key), to: to})
		return nil
	}
	_, there := c.heldAt(key)
	var err error
	if m.own {
		err = c.Move(key, to)
	} else {
		err = c.Rename(key, to)
	}
	if err != nil {
		return err
	}
	if there {
		m.done = append(m.done, undone{config: c, key: key, to: to})
	}
	return nil
}

// join appends write to the pending plane group for layer r.
func (m *making) join(r *remoteLayer, write planeWrite) {
	for i := range m.plane {
		if m.plane[i].layer == r {
			m.plane[i].writes = append(m.plane[i].writes, write)
			return
		}
	}
	m.plane = append(m.plane, planeGroup{layer: r, writes: []planeWrite{write}})
}

// send commits each batched Remote Config plane group and records its rollback writes.
func (m *making) send() error {
	for _, group := range m.plane {
		back, err := group.layer.applied(group.writes)
		if err != nil {
			return err
		}
		m.sent = append(m.sent, planeGroup{layer: group.layer, writes: back})
	}
	return nil
}

// undo reverts completed writes and plane groups in reverse order and joins any rollback errors with err.
func (m *making) undo(err error) error {
	for i := len(m.done) - 1; i >= 0; i-- {
		each := m.done[i]
		var back error
		switch {
		case each.to != "":
			back = each.config.Move(each.key[:strings.LastIndex(each.key, ".")+1]+each.to, each.key[strings.LastIndex(each.key, ".")+1:])
		case each.there && each.held == nil:
			back = each.config.putBack(each.key, Null)
		default:
			back = each.config.putBack(each.key, each.held)
		}
		err = errors.Join(err, back)
	}
	for i := len(m.sent) - 1; i >= 0; i-- {
		err = errors.Join(err, m.sent[i].layer.apply(m.sent[i].writes))
	}
	return err
}

// heldAt returns the raw stored value and presence flag from key's layer, ignoring managed pins and session overlays.
func (c *Config) heldAt(key string) (any, bool) {
	store, err := c.store(key)
	if err != nil {
		return nil, false
	}
	value, ok := lookup(store.stand().tree, c.planner().path(key))
	return copied(value), ok
}

// movable checks whether key can be renamed to to, validating key/name rules, entry depth, locks, and managed pins.
func (c *Config) movable(key, to string) error {
	look := c.planner()
	path := look.path(key)
	if err := writableKey(path); err != nil {
		return err
	}
	if err := KeyName(to); err != nil {
		return err
	}
	if len(path.parts) < 2 {
		return fmt.Errorf("%s cannot be renamed because it is not a table entry.", path.String())
	}
	target := keyPath{parts: slices.Clone(path.parts), match: slices.Clone(path.match)}
	target.parts[len(target.parts)-1] = to
	for _, each := range []keyPath{path, target} {
		if locked := c.lock(look, each); locked != nil {
			return locked
		}
	}
	for _, each := range []keyPath{path, target} {
		if _, pinned := c.pinnedAt(each); pinned {
			return c.pinLock(each.String(), false)
		}
	}
	return nil
}

// written returns all keys modified by p.
func (p *Plan) written() []string {
	keys := make([]string, 0, len(p.changes))
	for _, each := range p.changes {
		keys = append(keys, each.key)
	}
	return keys
}

// unlocked returns a lock error if any source key or rename target in p is locked.
func (p *Plan) unlocked() error {
	c := p.config
	for _, each := range p.changes {
		if locked := c.Lock(each.key); locked != nil {
			return locked
		}
		if each.to != "" {
			if locked := c.Lock(each.key[:strings.LastIndex(each.key, ".")+1] + each.to); locked != nil {
				return locked
			}
		}
	}
	return nil
}

// made invokes write in plan order: renames first, then updates, then removals.
func (p *Plan) made(write func(change) error) error {
	ordered := slices.Clone(p.changes)
	rank := func(each change) int {
		switch {
		case each.to != "":
			return 0
		case each.value != nil:
			return 1
		}
		return 2
	}
	slices.SortStableFunc(ordered, func(a, b change) int { return rank(a) - rank(b) })
	for _, each := range ordered {
		if err := write(each); err != nil {
			return err
		}
	}
	return nil
}
