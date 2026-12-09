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

// How a write a user asks for is kept: planned against what the listing of the settings shows a person, the values as written with their
// secrets masked, and what the settings file holds, so that every part sent back as it is listed stays exactly as the file holds it and
// only what the user changed is written, each part by its own key

// Value of a setting as it is listed for a person: every part the setting declares a secret that holds anything is the mask, unless it is
// one reference to a variable, which shows no secret and is listed as it is written. The rest as it is. Entries of a table and records of a
// list are masked by the fields their setting declares, at any depth, groups of fields among them
func Masked(setting Setting, value any) any {
	return masked(setting, value, false)
}

// Value of a setting as Listed lists it, all of it masked as one secret when secret says so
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

// One entry of a table, or one record of a list, masked by what its fields declare: the one value it is, or each field and group of fields
// it holds. A part nothing declares as it is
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

// The mask in place of a secret that holds anything, but for one reference to a variable, which is the secret's place and no secret
func hidden(value any) any {
	if text, ok := value.(string); ok && Reference(text) {
		return text
	}
	if filled(value) {
		return Hidden
	}
	return value
}

// Whether a value holds anything: text that is not empty, a list or a table with something in it, or any other value but nothing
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

// Whether a setting declares a secret: itself, or a field of its entries or of its records at any depth
func Secretive(setting Setting) bool {
	return setting.Secret || setting.Entry != nil && slices.ContainsFunc(setting.Entry.Fields, Secretive)
}

// Value of the setting under the key as it is listed for a person: what is in effect as Written reads it, masked as Masked masks it
func (c *Config) Listed(setting Setting) any {
	return Masked(setting, c.Written(setting.Key))
}

// What the settings file holds for the setting, nil when it holds nothing
func (c *Config) heldOf(setting Setting) any {
	return Dig(c.Held(c.Global(setting.Key)), setting.Key)
}

// Value sent to be kept for the setting, or for the part of it under the path inside it, with each part that is the mask where the setting
// declares a secret put back as the profile's settings file holds it there, and dropped where the file holds nothing there: the mask is
// never kept for a secret, and anything else sent there is a new secret. The entries of a table are found by their names, so an entry the
// value renames, the one name it adds while it takes out one other, holds what that one held. False when the value sent is the mask of a
// secret the file holds nothing of, or the mask of a secret setting sent whole, which leaves the secret as it is kept
func (c *Config) Restored(setting Setting, path string, sent any) (any, bool) {
	if !Secretive(setting) {
		return sent, true
	}
	// A secret sent whole is the mask or a new secret, whatever is kept
	if setting.Secret && path == "" {
		return sent, sent != Hidden
	}
	at := restore{setting: setting, shown: c.Listed(setting), held: c.heldOf(setting)}
	if path != "" {
		for name := range strings.SplitSeq(path, ".") {
			next, declared := at.step(name)
			if !declared {
				return sent, true
			}
			at = next
		}
	}
	switch {
	case at.secret() && sent == Hidden:
		// The mask is the secret as the file holds it, which a write that respells the entry it is in keeps under the new spelling
		return at.held, at.held != nil && at.held != Hidden
	case at.secret():
		return sent, true
	case at.entry:
		return entryRestored(at.setting, sent, at.shown, at.held)
	}
	return valueRestored(at.setting, sent, at.shown, at.held)
}

// A place inside the value of a setting as the setting declares it, with what the listing of the settings shows there and what the settings
// file holds there: the value of a setting, which may be a field of an entry. One entry of a table or a group of an entry's fields. Or a
// part inside a value the setting declares a secret, all of which is the secret
type restore struct {
	setting       Setting
	entry, inside bool
	shown, held   any
}

// Whether all that the place holds is a secret
func (p restore) secret() bool {
	return p.inside || !p.entry && p.setting.Secret
}

// Place one name further in: the field or the group of fields of an entry the name answers to as a declared key does, the entry of a table
// under the name, or the part of a secret under it. false for a part the setting declares nothing of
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
		// An entry that is one value is the value of its one field
		if field, one := p.setting.Entry.single(); one {
			next.setting, next.entry = field, false
		}
		return next, true
	}
	return restore{}, false
}

// Value sent for a setting with its secrets sent as the mask put back from what the settings file holds, shown being what the listing
// shows of it and held what the file holds. false for a secret sent as the mask where the file holds none, which is dropped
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

// Entries sent for a table, each with its secrets put back from the entry of the settings file it answers to: the one of the same name, in
// any case where the table's names ignore case. And where the entries sent add one name the listing does not show and leave out one other
// the file holds, the entry renamed, which answers to the one left out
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

// Name of the entry of the settings file that each entry sent for a table answers to: the one of the same name, in any case where the
// table's names ignore case. And where the entries sent add one name the listing does not show and leave out one other the file holds, the
// entry renamed, which answers to the one left out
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

// Records sent for a list, each with its secrets put back from the record of the settings file it answers to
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

// Place among the held records, as many as the settings file holds, of each record sent, -1 for one it answers to none of: first a record
// sent as the listing shows the record at its own place, then one sent as the listing shows exactly one other record no record took, and
// where the list keeps its length each record left at its own place while no record took it, a record changed where it stands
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

// One entry of a table, one record of a list or one group of an entry's fields, sent with its secrets put back from the one the settings
// file holds for it: the one value it is, or each of its declared fields and groups. false for an entry that is one secret sent as the mask
// where the file holds none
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

// Name of the entries of a table that a name answers to: the same name, or where the table's names ignore case the first in order of those
// that differ from it only in case. false when none does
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

// Entry of a table's value under the name it answers to, nil for none
func entryIn(value any, name string, caseless bool) any {
	entries, _ := value.(map[string]any)
	if have, ok := entryNamed(entries, name, caseless); ok {
		return entries[have]
	}
	return nil
}

// Value an entry holds for the declared field or group of the key, found in any case as a declared key answers. false when it holds none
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

// Whether two values are the same value: nothing, text and toggles alike, numbers of any kind by what they come to, lists item by item in
// order, a list of text the same as a list of the same items, and tables name by name in any order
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

// Whether two values are the same value as equal judges them
func Equal(a, b any) bool {
	return equal(a, b)
}

// Number a value holds, exactly. false for any other value and for a number with a point that is no number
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

// Items of a list as a list of anything, false for a value that is no list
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

// One write a value sent comes to: the key as the settings keep it and the value kept there, nil removing it; or, for a rename, the entry
// under the key given the name to in place
type change struct {
	key   string
	value any
	to    string
	// A rename read into a write of a whole table, which sent one name more and one name fewer, rather than asked for: when the owner of
	// the entry refuses it, the write is made as it was sent, the entry written whole under its new name as kept says and the old one taken
	// out
	inferred bool
	kept     any
	keep     bool
}

// A place a write reaches in the value of a setting: what is declared there, with what the listing of the settings answers there and what
// the settings file holds there, and whether there is anything at all in each. Where the file holds nothing for the setting, its default
// stands for what the file holds, as a value the file keeps takes the default's place
type reach struct {
	setting Setting
	// One entry of the setting's table, one record of its list or one group of an entry's fields, rather than a value of the setting
	entry bool
	// A part nothing declares: one inside an entry of free parts, or below a value that is no table
	free bool
	// Name the file holds the entry under where it spells it otherwise than the write, in a table whose names ignore case
	respelled   string
	shown, held any
	// Whether the listing answers anything there, and whether the file holds anything there
	listed, filed bool
}

// Place one name further in: the entry of a table under the name, found as the table's names answer. The declared field or group of fields
// of an entry the name answers to as a declared key does. Any other part of a value of tables under the name as written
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

// The entry as the value of its one field, for a table or a list whose entries are one value each. Any other place as it is
func (r reach) single() reach {
	if field, one := r.setting.Entry.single(); r.entry && one {
		r.setting, r.entry = field, false
	}
	return r
}

// Value kept for a part of a setting that a write sends. A part sent as the listing answers it is kept as the settings file holds it,
// references, spelling and all, and kept nowhere where the file holds nothing there, as another layer gives it. Any other part is kept as
// sent: a secret sent as the mask put back as the file holds it, kept nowhere where it holds none. A table, a list, an entry or a group of
// fields made of its own parts, each kept so in turn as far as the setting declares them. False for a part kept nowhere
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

// One entry of a table, one record of a list or one group of fields, of several fields or of free parts, each part kept as composed keeps
// it. false for an entry the file holds nothing of that comes out empty only because every part of it is kept nowhere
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

// Entries sent for a table, each kept as composed keeps it, an entry renamed as pairs finds it answering to the one it was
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

// Records sent for a list, each kept as composed keeps it, paired with the records the file holds as recordPlaces pairs them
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

// Items of a list of text as the setting's check left them, each one sent as the listing shows the item it is paired with kept as the file
// holds that item, every other one as the paths it names were written out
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

// Writes that keep a part sent for a place, each by its own key, so that no part the user did not change is written: nothing for a part
// sent as the listing answers it. Where the file holds a table or a group of values nothing declares there, each entry changed, added,
// renamed or taken out on its own. Where the file holds an entry or a group of fields there, each field and free part the same way;
// anything else, and a level where a name to write can't be one part of a key, written whole as composed keeps it. An entry the file
// spells otherwise where names ignore case is given the spelling sent in place first, then changed as any other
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
			// A group of values nothing declares is changed name by name as a table is, its names answering only as they are written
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

// Writes of the entries of a table the file holds, as edits makes them, an entry renamed given its new name in place and then changed as
// any other. false when a name to write can't be one part of a key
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
			// The entry renamed, or spelled again where names ignore case: the one the file holds given the name sent in place, then
			// changed
			at = r.step(have)
			at.respelled = have
			names = append(names, have)
		}
		part := edits(at, key+"."+name, sent[name])
		if paired && have != name && !(caseless && strings.EqualFold(have, name)) && len(part) > 0 && part[0].to != "" {
			// Another name rather than another spelling, which only the names sent tell: what the write comes to without the rename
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

// Writes of the fields, groups of fields and free parts of an entry the file holds, as edits makes them. false when a name to write can't
// be one part of a key
func entryEdits(r reach, key string, sent, held map[string]any) ([]change, bool) {
	answered := make(map[string]bool, len(sent))
	var out []change
	var names []string
	for _, name := range slices.Sorted(maps.Keys(sent)) {
		at := r.step(name)
		// A declared field or group is written under its key as declared, which the file holds it under too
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

// Whether a name the file holds in an entry answers to a declared field or group sent under its declared spelling
func answeredFold(answered map[string]bool, name string, r reach) bool {
	part, _, ok := r.setting.Entry.Declared(name)
	return ok && answered[part.Key]
}

// Whether every name can be one part of a key
func keyed(names []string) bool {
	return !slices.ContainsFunc(names, func(name string) bool { return KeyName(name) != nil })
}

// Value the listing shows at the place with the part under the names put in its place, nil taking it out, each name found as step finds it
// and the part kept under the name as the write spells it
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

// The writes a value sent for the key comes to, the key naming the setting whole or a part of it under the path inside it, to be made at
// once, every one checked first
type Plan struct {
	config  *Config
	key     string
	kept    any
	changes []change
}

// What a write of a value sent for the key comes to, the key naming the setting whole or a part of it under the path inside it. Sent is the
// value as it came, checked the value with its secrets put back and as the setting's check made it, and kept that value with the paths it
// names written out. A table, a list and a part of a table come to the writes that change in the settings file exactly the parts the user
// changed: nothing at all for a value sent as the listing answers it. A part sent as the listing answers it kept as the file holds it, and
// nothing the file does not hold written into it. Each part changed kept as sent, an entry renamed given its new name in place, and the
// place the key names, a list of text item by item, as checked. Where the file holds the table, each change is written by its own key, so
// the rest of the file is never written. Where it holds none, the value is written whole in the default's place. Anything else comes to
// the value checked, under the key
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
		for name := range strings.SplitSeq(inside, ".") {
			r = r.step(name)
		}
	}
	if sent != nil && r.listed && r.respelled == "" && equal(sent, r.shown) {
		return nil
	}
	// What the place itself takes: a value that is no table and no list as checked, a list of text item by item, anything else as sent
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
	// A part of a table the file holds nothing of, whose default holds entries, is written with the whole table, so the entries the default
	// gives stay as the default gives them
	if !inFile && inside != "" && filled(whole.DefaultValue()) {
		value, keep := composed(top, replacedIn(top, strings.Split(inside, "."), part))
		if !keep {
			return nil
		}
		return []change{{key: whole.Key, value: value}}
	}
	// The entry spelled otherwise by the file, where names ignore case, takes the spelling of the write in place before anything else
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

// Whether the plan writes nothing
func (p *Plan) Empty() bool {
	return len(p.changes) == 0
}

// Makes the writes of the plan as a user asks for them: one write of the value as checked where that is all it comes to, through Change;
// otherwise the value as checked handed first to the owner of the key, which checks it as it was sent, then every write checked and found
// unlocked, a write inside an entry renamed checked under the name the entry has until it is renamed, and only then made through the owner
// of its key, entries renamed first, then what is kept, then what is taken out, so that a refusal leaves the settings as they were and an
// entry renamed is never lost on the way. A rename only read into a whole table that its owner refuses gives way to the write as it was
// sent: the entry kept whole under its new name, the old one taken out. The plan is one change: the writes of Remote Config that no owner
// makes itself go to the plane as one change after every other write, so the plane takes all of them or none, and a write refused halfway,
// by an owner, a file or the plane, puts back what the earlier writes replaced as the settings held it themselves
func (p *Plan) Keep() error {
	if len(p.changes) == 1 && p.changes[0].to == "" && p.changes[0].key == p.key && equal(p.changes[0].value, p.kept) {
		c, end := p.config.together()
		defer end()
		return c.Change(p.key, p.kept)
	}
	return kept(false, p)
}

// Makes the writes of the plan as the owner of the key makes its own, past the guard of the key, which checked the value whole already:
// every write found unlocked first, then made as Keep makes them, as one change
func (p *Plan) Own() error {
	return kept(true, p)
}

// Makes the writes of every plan as one write, each as Keep makes it, such as the settings of a section sent as one table: every plan
// checked first, every write found unlocked and taken by the owner of its key before anything is written, and every file they write held
// from the first write to the last. The writes of Remote Config that no owner makes itself go to the plane as one change after every other
// write, and a write refused halfway puts back what the earlier writes replaced as the settings held it themselves, without the
// administrator's pins over it and without a session's layer, a failure to put one back said beside the refusal
func KeepAll(plans ...*Plan) error {
	return kept(false, plans...)
}

// Key of the entry a rename gives its new name
func renamedTo(each change) string {
	return each.key[:strings.LastIndex(each.key, ".")+1] + each.to
}

// Makes the writes of the plans as one change, as the owner of each key makes its own when own says so, otherwise as a user asks for them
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
	// Every write lands with no other write of the same files between them, the plans of other settings joining the same group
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
	// Every file the plans write is held before the first write, in the order of the files' paths, so a file that can't be held leaves
	// nothing half written and two groups that write the same files never hold one each while waiting for the other's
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

// Why the owner of a key the plan writes refuses it, nil when every owner takes every write: the value whole under the plan's key, then
// each write, a write inside an entry renamed checked under the name the entry has until it is renamed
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

// Writes of plans as they are made: what each write made at once replaced, to put back when a later one is refused, and the writes of
// Remote Config that go to the plane as one change once every other write is made
type making struct {
	own bool
	// Layers of Remote Config whose writes are made one by one, as one of them is made by its owner or rebased through a session's layer
	alone map[*remoteLayer]bool
	done  []undone
	plane []planeGroup
	// Groups the plane took, with the writes that put back what each replaced
	sent []planeGroup
}

// What one write made at once replaced: the value the settings held under the key themselves and whether they held anything there, or
// for a rename the entry given the name to, which goes back under its own name
type undone struct {
	config *Config
	key    string
	held   any
	there  bool
	to     string
}

// Writes of one profile's level of Remote Config made as one change
type planeGroup struct {
	layer  *remoteLayer
	writes []planeWrite
}

// Layer of Remote Config a write of the key goes to, nil for a file, and whether the write is made at once rather than in the change of
// the plane: one an owner makes itself, a rename by an owner that renames for itself, and one a session's layer decides, which is
// rebased as it is made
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

// Layer of Remote Config whose change of the plane a write of the key joins, nil for a write made at once
func (m *making) joins(c *Config, key string, rename bool) *remoteLayer {
	r, alone := m.route(c, key, rename)
	if r == nil || alone || m.alone[r] {
		return nil
	}
	return r
}

// Makes the writes of one plan, entries renamed first, then what is kept, then what is taken out. A rename only read into a whole table
// that its owner refuses gives way to the write as it was sent: the entry kept whole under its new name, the old one taken out last
func (m *making) plan(c *Config, p *Plan) error {
	// Entries whose rename gave way to the write as it was sent, by their new keys, and the old entries to take out after everything else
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

// Saves the value under the key, nil taking it out: at once through the owner of the key, or past it for a plan its owner makes, what the
// settings held there kept to put back. Or into the change of the plane, checked first as Set checks a write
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

// Gives the entry under the key the name to: at once through the owner of the key, or past it for a plan its owner makes. Or into the
// change of the plane, checked first as Rename and Move check it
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

// Adds the write to the change of the plane of the layer
func (m *making) join(r *remoteLayer, write planeWrite) {
	for i := range m.plane {
		if m.plane[i].layer == r {
			m.plane[i].writes = append(m.plane[i].writes, write)
			return
		}
	}
	m.plane = append(m.plane, planeGroup{layer: r, writes: []planeWrite{write}})
}

// Sends the change of the plane of each layer, each taken whole or refused whole, keeping what puts back each one taken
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

// Puts back what the writes made so far replaced, the last first, as the settings held it themselves, and returns the refusal with every
// failure to put one back said beside it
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

// What the settings of the key's scope hold under it themselves, without the administrator's pins over it and without a session's layer,
// and whether they hold anything there, a key held with no value among them
func (c *Config) heldAt(key string) (any, bool) {
	store, err := c.store(key)
	if err != nil {
		return nil, false
	}
	value, ok := lookup(store.stand().tree, c.planner().path(key))
	return copied(value), ok
}

// Why the entry under the key can't be given the name to, as Move refuses it, nil when it can: a key that can't be written, a name that
// can't be one part of a key, a key that names no entry, and a lock or a pin of the administrator on either name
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
		return fmt.Errorf("%s can't be renamed because it is not a table entry.", path.String())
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

// Keys the plan writes
func (p *Plan) written() []string {
	keys := make([]string, 0, len(p.changes))
	for _, each := range p.changes {
		keys = append(keys, each.key)
	}
	return keys
}

// Why a write of the plan can't be made here, nil when none is locked: an entry renamed under either of its names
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

// Makes every write of the plan with write, entries renamed first, then what is kept, then what is taken out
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
