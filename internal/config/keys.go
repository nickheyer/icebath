package config

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How a key answers to the names the settings hold, one rule for every scope: a config.yaml, the administrator's, Remote Config and what one
// session sets. A key is split on its dots and each part answers to the name spelled exactly as it is. A key icebath declares, a section, a
// setting or a field of an entry, is matched in any case when no name is spelled exactly so, and is written as it is declared. So is the
// name of a thing that has sections of its own, such as a provider or a server, whose names a lower case rule makes. The name of an entry
// of a table and every name inside a group of values answer only to the name spelled exactly, unless the table says that its names ignore
// case, as HTTP headers do. Anything else that nothing declares answers in any case and keeps the spelling it has.
//
// A name may hold dots, as a model or a chat room often does. A dot written \. in a key is a dot of the name its part is, and a backslash
// before anything else stays as it is. Where the settings hold a name with dots and the key spells it with plain dots, the longest run of
// the key's parts that the settings hold as one name is that name, so a name with dots that is there already is found however the key is
// typed, and only a new one needs \. to be made. A part of a key that goes into a list is the number of one of its items, from 0

// How one part of a key answers to the names held
type match uint8

const (
	// Only to the name spelled exactly as the part: a name a user gives
	exact match = iota
	// To the name spelled exactly, otherwise to the first in order that matches in any case, which keeps its spelling: a name nothing
	// declares
	loose
	// As loose, but written as the part spells it: a key icebath declares, or the name of an entry of a table whose names ignore case
	spelled
)

// What a part of a key is besides its name and how it answers to names
type mark uint8

const (
	// The settings may hold the part together with the parts after it as one name with dots: a name a person typed with plain dots, not
	// one icebath declares, not one written with \. and not one given whole
	joins mark = 1 << iota
	// The mapping the part names stays when a removal below it leaves it holding nothing, as it reads otherwise than nothing there does: an
	// entry of a table, which is there with no field of its own, and the value of a table setting or field that keepsEmpty says so of
	stays
)

// Key as the settings keep it: its parts, and how each answers to the names held
type keyPath struct {
	parts []string
	match []match
	// What each part is besides, none for the parts a path was made with otherwise
	marks []mark
	// Table setting the parts from from on are a path inside, and whether its entries are open as Setting.inside takes it: what says again
	// how those parts answer once the settings hold some of them as one name. nil for a key inside no table setting
	table *Setting
	from  int
	open  bool
}

// Key as a person types it: the parts joined by dots, each dot of a part written \.
func (p keyPath) String() string {
	return joinKey(p.parts)
}

// Adds a part taken whole, a name the settings hold as it is and never together with the parts beside it
func (p *keyPath) add(part string, how match) {
	p.push(part, how, 0)
}

// Adds a part with what it is besides
func (p *keyPath) push(part string, how match, marks mark) {
	// The parts the path was made with otherwise are nothing besides
	for len(p.marks) < len(p.parts) {
		p.marks = append(p.marks, 0)
	}
	p.parts, p.match, p.marks = append(p.parts, part), append(p.match, how), append(p.marks, marks)
}

// Adds the parts of a path inside a table setting, with what the table declares of them
func (p *keyPath) extend(inner keyPath) {
	from := len(p.parts)
	for i, part := range inner.parts {
		p.push(part, inner.match[i], inner.marked(i))
	}
	if inner.table != nil {
		p.table, p.from, p.open = inner.table, from+inner.from, inner.open
	}
}

// Copy of the path whose parts can be changed without changing the path
func (p keyPath) clone() keyPath {
	out := p
	out.parts, out.match, out.marks = slices.Clone(p.parts), slices.Clone(p.match), slices.Clone(p.marks)
	return out
}

// What the part at i is besides
func (p keyPath) marked(i int) mark {
	if i < 0 || i >= len(p.marks) {
		return 0
	}
	return p.marks[i]
}

// Whether the settings may hold the part at i together with the parts after it as one name
func (p keyPath) joinable(i int) bool {
	return p.marked(i)&joins != 0
}

// Whether a table setting's value reads otherwise once taken out than as a table of nothing: it may be null, or its default holds entries.
// A removal of its last entry keeps it
func (s Setting) keepsEmpty() bool {
	held, _ := s.Default.(map[string]any)
	return s.Nullable || len(held) > 0
}

// How many parts from i on the settings may hold as one name: those that may join, one after another. One for a part that joins none
func (p keyPath) run(i int) int {
	n := 0
	for i+n < len(p.parts) && p.joinable(i+n) {
		n++
	}
	return max(n, 1)
}

// Name that the parts from i on answer to among the names find looks in, and how many parts it takes: the longest run of two or more parts
// that may join, joined by dots, when a name is held so, otherwise the part alone. Each answers as the first part of it does. false when
// none answers
func (p keyPath) answer(i int, find func(name string, how match) (string, bool)) (string, int, bool) {
	for n := p.run(i); n > 1; n-- {
		if name, ok := find(strings.Join(p.parts[i:i+n], "."), p.match[i]); ok {
			return name, n, true
		}
	}
	name, ok := find(p.parts[i], p.match[i])
	return name, 1, ok
}

// Path with the n parts from i on taken as one name. Inside a table setting, the parts after the table's key answer as the table declares
// them with that name in place, so a field of an entry named with dots is the field it is
func (p keyPath) merged(i, n int) keyPath {
	out := keyPath{table: p.table, from: p.from, open: p.open}
	out.parts = slices.Concat(p.parts[:i], []string{strings.Join(p.parts[i:i+n], ".")}, p.parts[i+n:])
	out.match = slices.Concat(p.match[:i], p.match[i:i+1], p.match[i+n:])
	// The name stays as the first of its parts did, and joins nothing more
	out.marks = make([]mark, len(out.parts))
	for k := range out.marks {
		switch {
		case k < i:
			out.marks[k] = p.marked(k)
		case k == i:
			out.marks[k] = p.marked(i) &^ joins
		default:
			out.marks[k] = p.marked(k + n - 1)
		}
	}
	if p.table == nil || i < p.from {
		return out
	}
	// A part that ends in a backslash reads back as one with the part after it, and keeps what it was declared as
	if again := p.table.inside(joinKey(out.parts[p.from:]), p.open); len(again.parts) == len(out.parts)-p.from {
		copy(out.parts[p.from:], again.parts)
		copy(out.match[p.from:], again.match)
		copy(out.marks[p.from:], again.marks)
	}
	return out
}

// Whether a lock of names covers the path: its names start the path, each answering to one part as the part answers to names, or to a
// run of parts that may join, joined by dots
func (p keyPath) coveredBy(lock []string) bool {
	i := 0
	for _, name := range lock {
		if i >= len(p.parts) {
			return false
		}
		n, ok := 1, same(name, p.parts[i], p.match[i])
		for k := p.run(i); !ok && k > 1; k-- {
			n, ok = k, same(name, strings.Join(p.parts[i:i+k], "."), p.match[i])
		}
		if !ok {
			return false
		}
		i += n
	}
	return true
}

// Path of a key icebath registered, every part written as the key spells it
func registered(key string) keyPath {
	var path keyPath
	for _, part := range splitKey(key) {
		path.add(part, spelled)
	}
	return path
}

// Parts of a key as a person types it: split at each dot, a dot written \. kept in its part as a dot of the name, a backslash before
// anything else kept as it is
func splitKey(key string) []string {
	if !strings.Contains(key, `\`) {
		return strings.Split(key, ".")
	}
	var parts []string
	var part strings.Builder
	for i := 0; i < len(key); i++ {
		switch {
		case key[i] == '\\' && i+1 < len(key) && key[i+1] == '.':
			part.WriteByte('.')
			i++
		case key[i] == '.':
			parts = append(parts, part.String())
			part.Reset()
		default:
			part.WriteByte(key[i])
		}
	}
	return append(parts, part.String())
}

// First part of a key as a person types it, its dots as the name holds them, and the rest of the key as it is written. false for a key of
// one part
func cutKey(key string) (string, string, bool) {
	for i := 0; i < len(key); i++ {
		switch {
		case key[i] == '\\' && i+1 < len(key) && key[i+1] == '.':
			i++
		case key[i] == '.':
			return strings.ReplaceAll(key[:i], `\.`, "."), key[i+1:], true
		}
	}
	return strings.ReplaceAll(key, `\.`, "."), "", false
}

// Key of the parts as a person types it, each dot of a part written \. so that splitKey gives the parts back
func joinKey(parts []string) string {
	if !slices.ContainsFunc(parts, func(part string) bool { return strings.Contains(part, ".") }) {
		return strings.Join(parts, ".")
	}
	out := make([]string, len(parts))
	for i, part := range parts {
		out[i] = escaped(part)
	}
	return strings.Join(out, ".")
}

// Name as one part of a key a person types: each dot of it written \.
func escaped(name string) string {
	return strings.ReplaceAll(name, ".", `\.`)
}

// Parts of a key as a person types it, in order: split at each dot, a dot written \. kept in its part as a dot of the name it is
func Parts(key string) []string {
	return splitKey(key)
}

// Name as one part of a key a person types, so that a name with dots, such as a model's, is not taken for several: each dot written \.
func Escape(name string) string {
	return escaped(name)
}

// Whether two spellings name the same thing as the part answers to names
func same(a, b string, how match) bool {
	return a == b || how != exact && strings.EqualFold(a, b)
}

// Whether the key sits below the prefix, the prefix matched as the part answers to names
func below(key, prefix string, how match) bool {
	return len(key) > len(prefix) && key[len(prefix)] == '.' && same(key[:len(prefix)], prefix, how)
}

// Name of the names held that the part answers to: the one spelled exactly as it is, otherwise, unless it answers only so, the first in
// order that matches it in any case. false when none does
func pick(names []string, part string, how match) (string, bool) {
	if slices.Contains(names, part) {
		return part, true
	}
	found, ok := "", false
	if how == exact {
		return found, ok
	}
	for _, name := range names {
		if strings.EqualFold(name, part) && (!ok || name < found) {
			found, ok = name, true
		}
	}
	return found, ok
}

// Name of the mapping that the part answers to, false when none does
func pickIn(m map[string]any, part string, how match) (string, bool) {
	if _, ok := m[part]; ok || how == exact {
		return part, ok
	}
	return pick(slices.Collect(maps.Keys(m)), part, how)
}

// Walks the path through a tree of settings: in a mapping a run of parts it holds as one name with dots is that name, in a list a part is
// the number of an item from 0. The path as the tree takes it, each such run one part, and the value at its end, false when the tree holds
// nothing there, with the node the walk stopped at in its place. Each name the walk went through as the tree holds it is added to names,
// an item of a list by its number, unless names is nil
func walkTree(tree any, path keyPath, names *[]string) (keyPath, any, bool) {
	node := tree
	for i := 0; i < len(path.parts); i++ {
		if m, ok := node.(map[string]any); ok {
			name, n, found := path.answer(i, func(name string, how match) (string, bool) { return pickIn(m, name, how) })
			if !found {
				return path, node, false
			}
			if n > 1 {
				path = path.merged(i, n)
			}
			if names != nil {
				*names = append(*names, name)
			}
			node = m[name]
			continue
		}
		items, list := itemsOf(node)
		if !list {
			return path, node, false
		}
		at, ok := numbered(path.parts[i])
		if !ok || at >= len(items) {
			return path, node, false
		}
		if names != nil {
			*names = append(*names, strconv.Itoa(at))
		}
		node = items[at]
	}
	return path, node, true
}

// Where a path goes in a tree of settings, as walkTree walks it
type reached struct {
	// Path as the tree takes it, each run of parts it holds as one name with dots one part
	path keyPath
	// Names the path went through as the tree holds them, an item of a list by its number, as far as the tree holds the path
	names []string
	// Value at the end of the path, or the node the walk stopped at when the tree holds nothing there: a mapping that holds no name the
	// next part answers to, a list that has no item it names, or a value that is neither
	node  any
	found bool
}

func walked(tree any, path keyPath) reached {
	r := reached{names: []string{}}
	r.path, r.node, r.found = walkTree(tree, path, &r.names)
	return r
}

// Value under the path in a tree of settings, false when it holds nothing there
func lookup(tree map[string]any, path keyPath) (any, bool) {
	if tree == nil {
		return nil, false
	}
	_, value, ok := walkTree(tree, path, nil)
	if !ok {
		return nil, false
	}
	return value, true
}

// Path as the tree takes it: each run of parts the tree holds as one name with dots taken as one part, the parts after it inside a table
// setting answering as the table declares them then. What a write reads where it is to go
func joined(tree map[string]any, path keyPath) keyPath {
	path, _, _ = walkTree(tree, path, nil)
	return path
}

// Path as the tree takes it, as joined gives it, with each part that keeps the spelling held spelled as the tree holds it, as far as the
// tree holds the path
func resolve(tree map[string]any, path keyPath) keyPath {
	r := walked(tree, path)
	out := r.path.clone()
	for i, name := range r.names {
		if out.match[i] == loose {
			out.parts[i] = name
		}
	}
	return out
}

// Number of the item of a list a part names: decimal digits, from 0. false for a part that is not one. A number too long to read names
// an item past the end of any list
func numbered(part string) (int, bool) {
	if part == "" || strings.ContainsFunc(part, func(r rune) bool { return r < '0' || r > '9' }) {
		return 0, false
	}
	at, err := strconv.Atoi(part)
	if err != nil {
		return math.MaxInt, true
	}
	return at, true
}

// Place of the item that the part at i names in a list of count items, refused when the part is no number of an item or the list has
// no such item
func (p keyPath) item(count, i int) (int, error) {
	at, ok := numbered(p.parts[i])
	switch {
	case !ok:
		return 0, fmt.Errorf("%s holds a list there, so %s can't be written into it. Give the number of an item, from 0.",
			joinKey(p.parts[:i]), p.String())
	case at >= count:
		return 0, fmt.Errorf("%s has %s, so there is no item %s.", joinKey(p.parts[:i]), strs.Count(count, "item"), p.parts[i])
	}
	return at, nil
}

// Name held beside a part that making the part would shadow: one that starts with the part and a dot, the part matched as it answers to
// names, which a read of the key would find in place of what is made. Empty for none
func shadowed(names []string, part string, how match) string {
	for _, name := range names {
		if below(name, part, how) {
			return name
		}
	}
	return ""
}

// A write that would make a name beside one that holds it with a dot, which no read of the key would ever find
type PhantomError struct{ Key, Part, Held string }

func (e *PhantomError) Error() string {
	return fmt.Sprintf(`%s can't be written, because it would make %s beside %s, a name with a dot, and no read of the key would find it. `+
		`To write a name that has a dot, put a backslash before each of its dots, as in %s.`, e.Key, e.Part, e.Held, escaped(e.Held))
}

// Copy of a value of tables and lists that can be changed without changing the value
func copied(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = copied(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = copied(item)
		}
		return out
	}
	return value
}

// Value of a YAML document with every mapping keyed by text, as settings are read
func plain(value any) any {
	switch v := value.(type) {
	case map[string]any:
		for key, item := range v {
			v[key] = plain(item)
		}
		return v
	case map[any]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[fmt.Sprint(key)] = plain(item)
		}
		return out
	case []any:
		for i, item := range v {
			v[i] = plain(item)
		}
		return v
	}
	return value
}

// Why a name a user types for a new thing, such as an entry of a table, can't be one part of a key, nil when it can. A name with a dot is
// refused, as a key typed with plain dots takes it for several names; where a key is typed, such a name is written with \. for each dot
func KeyName(name string) error {
	switch {
	case strings.TrimSpace(name) == "":
		return errors.New("Type a name.")
	case strings.Contains(name, "."):
		return errors.New(`A name can't hold a dot. Use a dash or an underscore instead. In a key you type, write \. for a dot that is part of a name.`)
	}
	return nil
}

// Why a key can't be written, nil when it can: a part of it is empty
func writableKey(path keyPath) error {
	if len(path.parts) == 0 || slices.Contains(path.parts, "") {
		return fmt.Errorf("%q is not a valid setting key. Check for a leading or trailing dot, or two dots in a row.", path.String())
	}
	return nil
}

// Sections one lookup goes through: the fixed ones first, then those that come and go, made once and only when the fixed ones leave a key
// unfound. While sections that come and go are made, only the fixed ones, since making them reads keys
type finder struct {
	values      *Config
	registrants []Registrant
	// Fixed sections in the order they were registered, indexed by their keys
	fixed     *index
	fixedOnly bool
	moving    []Section
	made      bool
	// Sections each registrant made, by its place among the registrants, none for a fixed one
	madeBy [][]Section
	// built tracks registrants whose Sections were already computed for single-key lookups on this finder.
	built []bool
	// Sections that come and go indexed by their keys, for a reading once they are made
	movingIndex *index
	// What a reading keeps: each section it found as the profile of the values reads it, for the whole reading, and what it read of the
	// settings, until a write drops it. nil for a lookup of no reading
	of, stood *keeps
	// Where a reading made while sections are made keeps those that come and go, once the first of its lookups that needs them has made
	// them, for its other lookups
	later *handed
}

// Sections that come and go as they were made for a reading, nil until every one of them is made: what the settings handed to their makers
// find keys in, and what the lookups of a reading made while sections are made go through once one of them made them
type handed struct {
	look atomic.Pointer[finder]
}

// Finder of the sections made, nil before they all are and for no sections
func (h *handed) made() *finder {
	if h == nil {
		return nil
	}
	return h.look.Load()
}

// Finder of every section, whatever reads through it
func (c *Config) lookup() *finder {
	// One reading of many keys finds them all in the sections made for it, each lookup on a copy of its own to narrow
	if c.look != nil {
		look := *c.look
		if made := look.later.made(); !look.made && made != nil {
			look.moving, look.madeBy, look.movingIndex, look.made = made.moving, made.madeBy, made.movingIndex, true
		}
		return &look
	}
	// Settings handed to the makers of a reading's sections find keys in those sections once all are made, read as these settings read them
	if made := c.handed.made(); made != nil {
		look := *made
		look.values = c
		return &look
	}
	return c.indexedSnapshot().finder(c)
}

// Finder whose sections that come and go are made already for these settings: the reading's, or that of the reading these settings were
// handed to the makers of. nil for none
func (c *Config) madeLook() *finder {
	switch {
	case c.look == nil:
		return c.handed.made()
	case c.look.made:
		return c.look
	}
	return c.look.later.made()
}

// Finder of the sections a key of these settings is planned with: the fixed ones alone while sections that come and go are made
func (c *Config) planner() *finder {
	f := c.lookup()
	f.fixedOnly = c.making
	return f
}

// Sections that come and go, made the first time they are asked for
func (f *finder) movingSections() []Section {
	// A lookup narrowed to the fixed sections reads none of those made, though the reading it belongs to made them
	if f.fixedOnly {
		return nil
	}
	if f.made {
		return f.moving
	}
	f.made = true
	if f.madeBy == nil {
		f.madeBy = make([][]Section, len(f.registrants))
	}
	// The settings a reading hands the makers, and the other lookups of a reading made while sections are made, find what is made here once
	// it all is
	var after *handed
	switch {
	case f.later != nil:
		after = f.later
	case f.stood != nil:
		after = &handed{}
	}
	for i, registrant := range f.registrants {
		if _, fixed := registrant.(Sections); fixed {
			continue
		}
		var sections []Section
		if f.built != nil && f.built[i] {
			sections = f.madeBy[i]
		} else {
			values := f.values.makingSections()
			values.handed = after
			sections = registrant.Sections(values)
		}
		start := len(f.moving)
		f.moving = append(f.moving, sections...)
		f.madeBy[i] = f.moving[start:len(f.moving):len(f.moving)]
		if f.built != nil {
			f.built[i] = true
		}
	}
	if after != nil {
		f.movingIndex = indexOf(f.moving)
		// The sections alone, what the reading keeps staying the reading's
		made := *f
		made.fixedOnly, made.of, made.stood, made.later = false, nil, nil, nil
		after.look.CompareAndSwap(nil, &made)
	}
	return f.moving
}

// movingFor returns dynamic sections relevant to key, skipping Scoped registrants whose prefixes do not match key.
func (f *finder) movingFor(key string) []Section {
	if f.fixedOnly {
		return nil
	}
	if f.made {
		return f.moving
	}
	if key == "" || f.later != nil || f.stood != nil {
		return f.movingSections()
	}
	if f.madeBy == nil {
		f.madeBy = make([][]Section, len(f.registrants))
		f.built = make([]bool, len(f.registrants))
	}
	var sections []Section
	for i, registrant := range f.registrants {
		if _, fixed := registrant.(Sections); fixed {
			continue
		}
		if scoped, ok := registrant.(Scoped); ok && !scopedMatches(scoped.Prefixes(), key) {
			continue
		}
		if !f.built[i] {
			values := f.values.makingSections()
			f.madeBy[i] = slices.Clip(registrant.Sections(values))
			f.built[i] = true
		}
		sections = append(sections, f.madeBy[i]...)
	}
	return sections
}

func scopedMatches(prefixes []string, key string) bool {
	for _, prefix := range prefixes {
		if nearby(prefix, key) {
			return true
		}
	}
	return false
}

// Every section, the fixed ones as they were registered and those that come and go as they were made for the finder, in the order of their
// registrants, as the profile of the values reads them
func (f *finder) sections(values *Config) []Section {
	var sections []Section
	for i, registrant := range f.registrants {
		made := f.madeBy[i]
		if fixed, ok := registrant.(Sections); ok {
			made = fixed
		}
		for _, section := range made {
			sections = append(sections, section.of(values))
		}
	}
	return sections
}

// Section at the place among those indexed, as the profile read through the finder reads it, made once for a reading
func (f *finder) sectionOf(x *index, at int) Section {
	section := x.sections[at]
	if x.profiled != nil && !x.profiled[at] {
		return section
	}
	return keep(f.of, placeOf{in: x, at: at}, func() Section { return section.of(f.values) })
}

// Place of a section among those of one index
type placeOf struct {
	in *index
	at int
}

// Setting registered under the key with its section, as the profile read through the finder reads them: one spelled exactly as the key
// first, then one that matches it in any case
func (f *finder) setting(key string) (Section, Setting, bool) {
	key = strings.TrimSpace(key)
	for _, how := range []match{exact, spelled} {
		if at, ok := f.fixed.setting(key, how); ok {
			section := f.sectionOf(f.fixed, at.section)
			return section, section.Settings[at.setting], true
		}
		if f.movingIndex == nil {
			if section, setting, ok := find(f.movingFor(key), key, how); ok {
				return section.of(f.values), setting.of(f.values), true
			}
		} else if !f.fixedOnly {
			if at, ok := f.movingIndex.setting(key, how); ok {
				section := f.sectionOf(f.movingIndex, at.section)
				return section, section.Settings[at.setting], true
			}
		}
	}
	return Section{}, Setting{}, false
}

// settingOnly finds the setting registered under key without cloning its whole Section slice.
func (f *finder) settingOnly(key string) (Setting, bool) {
	key = strings.TrimSpace(key)
	for _, how := range []match{exact, spelled} {
		if at, ok := f.fixed.setting(key, how); ok {
			return f.fixed.sections[at.section].Settings[at.setting].of(f.values), true
		}
		if f.movingIndex == nil {
			if _, setting, ok := find(f.movingFor(key), key, how); ok {
				return setting.of(f.values), true
			}
		} else if !f.fixedOnly {
			if at, ok := f.movingIndex.setting(key, how); ok {
				return f.movingIndex.sections[at.section].Settings[at.setting].of(f.values), true
			}
		}
	}
	return Setting{}, false
}

// Section registered under the key, as the profile read through the finder reads it: one spelled exactly as the key first, then one that
// matches it in any case
func (f *finder) section(key string) (Section, bool) {
	key = strings.TrimSpace(key)
	for _, how := range []match{exact, spelled} {
		if at, ok := f.fixed.section(key, how); ok {
			return f.sectionOf(f.fixed, at), true
		}
		if f.movingIndex == nil {
			if section, ok := findSection(f.movingFor(key), key, how); ok {
				return section.of(f.values), true
			}
		} else if !f.fixedOnly {
			if at, ok := f.movingIndex.section(key, how); ok {
				return f.sectionOf(f.movingIndex, at), true
			}
		}
	}
	return Section{}, false
}

// Sections in the order lookups go through them, their keys and the keys of their settings indexed as a key answers to them, so a lookup
// looks at the few that can answer to a key rather than going through them all. Sections alone, gone through in order, until indexOf
// indexes them
type index struct {
	sections []Section
	// Whether a setting of the section takes values of the profile its settings are read for
	profiled []bool
	// Places of the sections by key, and by the form every spelling of the key in any case shares, each in order
	sectionAt, sectionFolded map[string][]int
	// Places of the settings by key, and by that form, each in order
	settingAt, settingFolded map[string][]spot
	// Places of the sections by that form of each key above their own
	beneath map[string][]int
}

// Place of a setting: that of its section among the sections, and its own among the settings of that section
type spot struct {
	section, setting int
}

func indexOf(sections []Section) *index {
	x := &index{sections: sections, profiled: make([]bool, len(sections)), sectionAt: map[string][]int{}, sectionFolded: map[string][]int{},
		settingAt: map[string][]spot{}, settingFolded: map[string][]spot{}, beneath: map[string][]int{}}
	for i, section := range sections {
		x.sectionAt[section.Key] = append(x.sectionAt[section.Key], i)
		key := folded(section.Key)
		x.sectionFolded[key] = append(x.sectionFolded[key], i)
		for at := range len(section.Key) {
			if section.Key[at] == '.' {
				above := folded(section.Key[:at])
				x.beneath[above] = append(x.beneath[above], i)
			}
		}
		for j, setting := range section.Settings {
			at := spot{section: i, setting: j}
			x.settingAt[setting.Key] = append(x.settingAt[setting.Key], at)
			key := folded(setting.Key)
			x.settingFolded[key] = append(x.settingFolded[key], at)
			x.profiled[i] = x.profiled[i] || setting.profiled()
		}
	}
	return x
}

// Place of the first setting that find gives for the key, as the part answers to names, false when none answers
func (x *index) setting(key string, how match) (spot, bool) {
	if x.settingAt == nil {
		for i, section := range x.sections {
			if !below(key, section.Key, how) {
				continue
			}
			for j, setting := range section.Settings {
				if same(setting.Key, key, how) {
					return spot{section: i, setting: j}, true
				}
			}
		}
		return spot{}, false
	}
	places := x.settingAt[key]
	if how != exact {
		places = x.settingFolded[folded(key)]
	}
	for _, at := range places {
		section := x.sections[at.section]
		if below(key, section.Key, how) && same(section.Settings[at.setting].Key, key, how) {
			return at, true
		}
	}
	return spot{}, false
}

// Place of the first section that findSection gives for the key, as the part answers to names, false when none answers
func (x *index) section(key string, how match) (int, bool) {
	if x.sectionAt == nil {
		for i, section := range x.sections {
			if same(section.Key, key, how) {
				return i, true
			}
		}
		return 0, false
	}
	places := x.sectionAt[key]
	if how != exact {
		places = x.sectionFolded[folded(key)]
	}
	for _, at := range places {
		if same(x.sections[at].Key, key, how) {
			return at, true
		}
	}
	return 0, false
}

// Sections on the way to the key and below it in order, every one for no key: those near gives
func (x *index) near(key string) []Section {
	switch {
	case key == "":
		return slices.Clip(x.sections)
	case x.sectionFolded == nil:
		return near(x.sections, key)
	}
	whole := folded(key)
	places := slices.Concat(x.sectionFolded[whole], x.beneath[whole])
	for at := range len(key) {
		if key[at] == '.' {
			places = append(places, x.sectionFolded[folded(key[:at])]...)
		}
	}
	slices.Sort(places)
	var out []Section
	for i, at := range places {
		if i > 0 && places[i-1] == at {
			continue
		}
		if section := x.sections[at]; nearby(section.Key, key) {
			out = append(out, section)
		}
	}
	return out
}

// Sections on the way to the key and below it in order, every one for no key
func near(sections []Section, key string) []Section {
	var out []Section
	for _, section := range sections {
		if nearby(section.Key, key) {
			out = append(out, section)
		}
	}
	return out
}

// Whether the section of the key is on the way to the key or below it, any section for no key
func nearby(section, key string) bool {
	return key == "" || same(section, key, spelled) || below(section, key, spelled) || below(key, section, spelled)
}

// folded returns the key's case-folded form, the same for every spelling in any case, matching strings.EqualFold: each letter becomes
// the smallest letter in its simple case folding orbit, such as K for both k and the Kelvin sign
func folded(key string) string {
	ascii, lower := true, false
	for i := range len(key) {
		switch b := key[i]; {
		case b >= utf8.RuneSelf:
			ascii = false
		case 'a' <= b && b <= 'z':
			lower = true
		}
	}
	if ascii {
		if !lower {
			return key
		}
		out := []byte(key)
		for i, b := range out {
			if 'a' <= b && b <= 'z' {
				out[i] = b - 'a' + 'A'
			}
		}
		return string(out)
	}
	var out strings.Builder
	out.Grow(len(key))
	for _, r := range key {
		least := r
		for other := unicode.SimpleFold(r); other != r; other = unicode.SimpleFold(other) {
			least = min(least, other)
		}
		out.WriteRune(least)
	}
	return out.String()
}

func findSection(sections []Section, key string, how match) (Section, bool) {
	for _, section := range sections {
		if same(section.Key, key, how) {
			return section, true
		}
	}
	return Section{}, false
}

// Table setting a key below it names a part of, with the path of the part inside the table as the key spells it, a dot of a name written
// \. as in the key
func (f *finder) under(key string) (Setting, string, bool) {
	parts := splitKey(strings.TrimSpace(key))
	for n := len(parts) - 1; n > 0; n-- {
		if setting, ok := f.settingOnly(joinKey(parts[:n])); ok {
			if setting.Kind() != Table {
				break
			}
			return setting, joinKey(parts[n:]), true
		}
	}
	return Setting{}, "", false
}

// Key as the settings keep it: a setting's key as it is registered, a key inside a table setting with the names of its entries as written
// and its declared fields as declared, any other with the sections it names spelled as registered. A part written with \. is one name with
// dots, and a name typed with plain dots may be held with the parts after it as one name, as the settings a read or a write goes to hold it
func (f *finder) path(key string) keyPath {
	key = strings.TrimSpace(key)
	if key == "" {
		return keyPath{}
	}
	if setting, ok := f.settingOnly(key); ok {
		return registered(setting.Key)
	}
	if table, rest, ok := f.under(key); ok {
		path := registered(table.Key)
		if table.keepsEmpty() {
			path.marks[len(path.marks)-1] |= stays
		}
		path.extend(table.inside(rest, f.fixedOnly))
		return path
	}
	var path keyPath
	for _, part := range splitKey(key) {
		path.push(part, loose, asName(part))
	}
	// A name written with \. is no section, nor is any part after it
	for n := 1; n <= len(path.parts) && !strings.Contains(path.parts[n-1], "."); n++ {
		section, ok := f.section(strings.Join(path.parts[:n], "."))
		if !ok {
			break
		}
		path.parts[n-1], path.match[n-1], path.marks[n-1] = section.Key[strings.LastIndex(section.Key, ".")+1:], spelled, 0
	}
	return path
}

// What a part a person typed for a name is besides: one the settings may hold with the parts after it as one name, unless it was written
// with \. and so is one name with dots already
func asName(part string) mark {
	if strings.Contains(part, ".") {
		return 0
	}
	return joins
}

// Parts of a path inside the table's value: the name of an entry as written, answering in any case where the table says that its names
// ignore case. A declared field of an entry as declared. The names inside a group of values as written. While sections that come and go
// are made, open, the names inside an entry of a table that declares no fields are declared by nothing known, and answer in any case. The
// names a person gives may be held with the parts after them as one name with dots, and the path keeps the table to say again how the
// parts after such a name answer. An entry stays when a removal empties it, as does a field that is a table keepsEmpty says so of
func (s Setting) inside(rest string, open bool) keyPath {
	path := keyPath{table: &s, open: open}
	table, entry, free := &s, (*Entry)(nil), exact
	for _, part := range splitKey(rest) {
		switch {
		case table != nil:
			how := exact
			if table.Entry != nil && table.Entry.IgnoreCase {
				how = spelled
			}
			path.push(part, how, asName(part)|stays)
			if open && len(table.Entry.fields()) == 0 {
				free = loose
			}
			entry, table = table.Entry, nil
			if field, one := entry.single(); one {
				entry = nil
				if field.Kind() == Table {
					table = &field
				}
			}
		case entry != nil:
			if head, group, grouped := entry.group(part); grouped {
				// A group of the entry's fields holds them as an entry of its own does
				path.add(head, spelled)
				entry = group
				continue
			}
			field, ok := entry.field(part)
			entry = nil
			if !ok {
				path.push(part, free, asName(part))
				continue
			}
			if field.Kind() != Table {
				path.add(field.Key, spelled)
				continue
			}
			table = &field
			if field.keepsEmpty() {
				path.push(field.Key, spelled, stays)
			} else {
				path.add(field.Key, spelled)
			}
		default:
			path.push(part, free, asName(part))
		}
	}
	return path
}

// Fields an entry declares, none for no entry
func (e *Entry) fields() []Setting {
	if e == nil {
		return nil
	}
	return e.Fields
}

// Field of an entry that holds one value, false for an entry of named fields or of none
func (e *Entry) single() (Setting, bool) {
	if e == nil || len(e.Fields) != 1 || e.Fields[0].Key != "" {
		return Setting{}, false
	}
	return e.Fields[0], true
}

// Named field of an entry the name answers to as a declared key does, a field of a group of its fields aside
func (e *Entry) field(name string) (Setting, bool) {
	if e == nil {
		return Setting{}, false
	}
	var keys []string
	for _, field := range e.Fields {
		if field.Key != "" && !strings.Contains(field.Key, ".") {
			keys = append(keys, field.Key)
		}
	}
	key, ok := pick(keys, name, spelled)
	if !ok {
		return Setting{}, false
	}
	at := slices.IndexFunc(e.Fields, func(field Setting) bool { return field.Key == key })
	return e.Fields[at], true
}

// Group of fields of an entry the name answers to as a declared key does: the fields whose keys start with the name of the group and a dot,
// each keyed by the rest of its key, as the fields of an entry of its own. A field whose key holds a dot is a field of such a group, kept
// in the entry's value under the group's name, so an entry holds groups of values such as how it signs in. The name of the group as
// declared, false for a name no group has
func (e *Entry) group(name string) (string, *Entry, bool) {
	if e == nil {
		return "", nil, false
	}
	var heads []string
	for _, field := range e.Fields {
		if head, _, grouped := strings.Cut(field.Key, "."); grouped && !slices.Contains(heads, head) {
			heads = append(heads, head)
		}
	}
	head, ok := pick(heads, name, spelled)
	if !ok {
		return "", nil, false
	}
	group := &Entry{}
	for _, field := range e.Fields {
		if rest, inside := strings.CutPrefix(field.Key, head+"."); inside {
			field.Key = rest
			group.Fields = append(group.Fields, field)
		}
	}
	return head, group, true
}

// The declared field of an entry that the name answers to as a declared key does, or the group of its fields under the name: a group is
// given as a setting keyed by the name of the group as declared, a table of named values whose entry declares the fields of the group, and
// group says so. False for a name the entry declares nothing under
func (e *Entry) Declared(name string) (part Setting, group bool, ok bool) {
	if field, found := e.field(name); found {
		return field, false, true
	}
	if head, fields, found := e.group(name); found {
		return Setting{Key: head, Title: head, Default: map[string]any{}, Entry: fields}, true, true
	}
	return Setting{}, false, false
}

// Part of a table's value under a path inside it, nil when it holds nothing there
func (s Setting) dig(value any, rest string) any {
	table, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	found, _ := lookup(table, s.inside(rest, false))
	return found
}

// What icebath declares at one place in the tree of settings: the names below it as declared and the setting kept there
type declared struct {
	below   map[string]*declared
	setting *Setting
	// Answers only to its name spelled exactly: the name of a thing that has sections of its own
	exact bool
}

// Tree of what the sections declare. A section that comes and goes under another names a thing with the parts its key adds to the key of
// the section it sits under, and those answer only exactly
func schema(fixed, moving []Section) *declared {
	root := &declared{}
	for _, section := range fixed {
		root.declare(section, -1)
	}
	for _, section := range moving {
		own := -1
		if section.Parent != "" {
			own = strings.Count(section.Parent, ".") + 1
		}
		root.declare(section, own)
	}
	return root
}

// Adds the section and its settings, the parts of its key from the one at own on names when own is not negative
func (d *declared) declare(section Section, own int) {
	d.at(section.Key, own)
	for i := range section.Settings {
		setting := section.Settings[i]
		d.at(setting.Key, -1).setting = &setting
	}
}

// Place of the key, made when it is not there. The parts from the one at own on are names when own is not negative
func (d *declared) at(key string, own int) *declared {
	node := d
	for i, part := range strings.Split(key, ".") {
		if node.below == nil {
			node.below = map[string]*declared{}
		}
		next := node.below[part]
		if next == nil {
			next = &declared{exact: own >= 0 && i >= own}
			node.below[part] = next
		}
		node = next
	}
	return node
}

// Declared name below the place that the name answers to and what is declared there. The name itself and nil for one nothing declares
func (d *declared) child(name string) (string, *declared) {
	if d == nil {
		return name, nil
	}
	if next, ok := d.below[name]; ok {
		return name, next
	}
	var keys []string
	for key, next := range d.below {
		if !next.exact {
			keys = append(keys, key)
		}
	}
	if key, ok := pick(keys, name, spelled); ok {
		return key, d.below[key]
	}
	return name, nil
}

// What one entry of the table at the place holds: the thing of the name when it has sections of its own, with the fields the table declares
func (d *declared) entry(name string) *declared {
	fields := entryOf(d.setting.Entry)
	thing := d.below[name]
	switch {
	case thing == nil:
		return fields
	case fields == nil || fields.setting != nil:
		return thing
	}
	out := &declared{below: maps.Clone(thing.below), setting: thing.setting, exact: thing.exact}
	if out.below == nil {
		out.below = map[string]*declared{}
	}
	for key, field := range fields.below {
		if _, ok := out.below[key]; !ok {
			out.below[key] = field
		}
	}
	return out
}

// What one entry declares: its named fields, or the one value it is. nil for an entry of no fields
func entryOf(entry *Entry) *declared {
	if entry == nil || len(entry.Fields) == 0 {
		return nil
	}
	if field, one := entry.single(); one {
		return &declared{setting: &field}
	}
	out := &declared{below: map[string]*declared{}}
	for i := range entry.Fields {
		field := entry.Fields[i]
		if field.Key == "" {
			continue
		}
		// A field of a group sits below the name of its group, which declares nothing but the names below it
		node, parts := out, strings.Split(field.Key, ".")
		for _, part := range parts[:len(parts)-1] {
			next := node.below[part]
			if next == nil {
				next = &declared{below: map[string]*declared{}}
				node.below[part] = next
			}
			node = next
		}
		node.below[parts[len(parts)-1]] = &declared{setting: &field}
	}
	return out
}

// Whether the place is a table whose entries are named in any case
func (d *declared) caseless() bool {
	return d != nil && d.setting != nil && d.setting.Kind() == Table && d.setting.Entry != nil && d.setting.Entry.IgnoreCase
}

// Place one name further down: an entry of a table, otherwise the declared name below
func (d *declared) step(name string) *declared {
	if d == nil {
		return nil
	}
	if d.setting != nil {
		if d.setting.Kind() == Table {
			return d.entry(name)
		}
		return nil
	}
	_, next := d.child(name)
	return next
}

// Place of the path below this one
func (d *declared) walk(parts []string) *declared {
	node := d
	for _, part := range parts {
		node = node.step(part)
	}
	return node
}

// What one record of a list of records holds, nil for any other place
func (d *declared) record() *declared {
	if d == nil || d.setting == nil || d.setting.Kind() != List {
		return nil
	}
	return entryOf(d.setting.Entry)
}

// Value with the names icebath declares in it spelled as declared, two that then share a spelling merged into one: the one spelled so
// already wins, otherwise the first in order. Names of entries and names inside groups of values stay as written
func (d *declared) canon(value any) any {
	if d == nil {
		return value
	}
	if items, ok := value.([]any); ok {
		record := d.record()
		if record == nil {
			return value
		}
		out := make([]any, len(items))
		for i, item := range items {
			out[i] = record.canon(item)
		}
		return out
	}
	m, ok := value.(map[string]any)
	if !ok {
		return value
	}
	out := make(map[string]any, len(m))
	if d.setting != nil {
		if d.setting.Kind() != Table {
			return value
		}
		for name, item := range m {
			out[name] = d.entry(name).canon(item)
		}
		return out
	}
	from := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(m)) {
		spelling, next := d.child(name)
		item := next.canon(m[name])
		have, taken := from[spelling]
		switch {
		case !taken:
			out[spelling], from[spelling] = item, name
		case name == spelling && have != spelling:
			out[spelling], from[spelling] = merged(item, out[spelling]), name
		default:
			out[spelling] = merged(out[spelling], item)
		}
	}
	return out
}

// Value of the winner with the names only the other holds added, mappings merged all the way down
func merged(winner, other any) any {
	w, ok := winner.(map[string]any)
	o, both := other.(map[string]any)
	if !ok || !both {
		return winner
	}
	out := maps.Clone(w)
	for key, item := range o {
		if have, ok := out[key]; ok {
			out[key] = merged(have, item)
		} else {
			out[key] = item
		}
	}
	return out
}

// Mapping with the keys the administrator pins over the value's, which a pin of keys below a table setting adds to rather than replaces;
// an entry of a table whose names ignore case replaces the one its name matches in any case
func overlay(value, pin any, place *declared) any {
	base, okBase := value.(map[string]any)
	over, okOver := pin.(map[string]any)
	if !okBase || !okOver {
		return pin
	}
	out := maps.Clone(base)
	for _, key := range slices.Sorted(maps.Keys(over)) {
		held := key
		if place.caseless() {
			if name, ok := pickIn(out, key, spelled); ok {
				held = name
			}
		}
		item := overlay(out[held], over[key], place.step(key))
		delete(out, held)
		out[key] = item
	}
	return out
}

// Sections on the way to the key and below it, the fixed ones and those that come and go
func (f *finder) related(key string, moving bool) (fixed, made []Section) {
	fixed = f.fixed.near(key)
	if moving {
		if f.movingIndex != nil && !f.fixedOnly {
			made = f.movingIndex.near(key)
		} else {
			made = near(f.movingFor(key), key)
		}
	}
	return fixed, made
}

// What is declared at the key, from the sections on the way to it and below it: the fixed ones, and those that come and go when they are made
// already, or may be made and the fixed ones leave the names below the key undeclared: a setting that is a table whose entries declare no
// fields, or no setting
func (f *finder) place(path keyPath) *declared {
	key := path.String()
	if !f.made {
		fixed, _ := f.related(key, false)
		at := schema(fixed, nil).walk(path.parts)
		if f.fixedOnly || at != nil && at.setting != nil && (at.setting.Kind() != Table || len(at.setting.Entry.fields()) > 0) {
			return at
		}
	}
	fixed, moving := f.related(key, true)
	return schema(fixed, moving).walk(path.parts)
}

// Default of what is declared at the path: a setting's own, the part of a table setting's default under the path inside it, or for a key
// above settings, such as a section's, a mapping of the defaults of every setting below it by their keys. nil where nothing declares one.
// What a session that leaves the user's settings out reads where its layer sets nothing, which defaultBranch takes out of its view
func (f *finder) defaultAt(path keyPath) any {
	key := path.String()
	if setting, ok := f.settingOnly(key); ok {
		return setting.DefaultValue()
	}
	if table, rest, ok := f.under(key); ok {
		return table.dig(table.DefaultValue(), rest)
	}
	fixed, moving := f.related(key, !f.fixedOnly)
	var out map[string]any
	for _, section := range slices.Concat(fixed, moving) {
		for _, setting := range section.Settings {
			if !below(setting.Key, key, spelled) {
				continue
			}
			if out == nil {
				out = map[string]any{}
			}
			node, parts := out, splitKey(setting.Key[len(key)+1:])
			for _, part := range parts[:len(parts)-1] {
				next, ok := node[part].(map[string]any)
				if !ok {
					next = map[string]any{}
					node[part] = next
				}
				node = next
			}
			node[parts[len(parts)-1]] = setting.DefaultValue()
		}
	}
	if out == nil {
		return nil
	}
	return out
}

// Tree of everything the sections declare, those that come and go too unless they are being made
func (f *finder) schema() *declared {
	fixed, moving := f.related("", !f.fixedOnly)
	return schema(fixed, moving)
}
