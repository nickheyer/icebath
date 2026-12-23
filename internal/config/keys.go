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

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Key matching rules shared across all config scopes (config.yaml, managed overrides, Remote Config, and session layers).
// Keys split on unescaped dots. Declared keys (sections, settings, entry fields, and dynamic-parent prefixes) match case-insensitively
// with fallback and normalize to declared casing. Table entry names and group field names require exact case unless IgnoreCase is set.
// Undeclared keys match case-insensitively while preserving existing casing.
//
// Literal dots inside key segments are escaped as "\.", and trailing backslashes stay literal. When an unescaped dotted segment matches an
// existing key containing dots, the longest matching dotted prefix is fused automatically. Sequence indices are 0-based integers.

// match specifies case-sensitivity and normalization behavior for a key segment.
type match uint8

const (
	// exact requires exact string equality (used for user-defined entry names).
	exact match = iota
	// loose matches case-insensitively while preserving the stored casing.
	loose
	// spelled matches case-insensitively and normalizes to the declared spelling.
	spelled
)

// mark stores extra matching and pruning flags for a key segment.
type mark uint8

const (
	// joins allows consecutive segments to fuse into a single key containing dots.
	joins mark = 1 << iota
	// stays prevents removal of an empty mapping at this segment when emptiness changes semantics.
	stays
)

// keyPath represents a parsed config key path with per-segment matching and pruning rules.
type keyPath struct {
	parts []string
	match []match
	// Per-segment mark flags (padded with 0 for segments added without marks).
	marks []mark
	// Enclosing table setting starting at segment index `from`, used to recompute inner matching after fusing dotted entry names.
	table *Setting
	from  int
	open  bool
}

// String formats keyPath in user syntax with literal segment dots escaped as "\.".
func (p keyPath) String() string {
	return joinKey(p.parts)
}

// add appends a literal non-joinable segment with match mode how.
func (p *keyPath) add(part string, how match) {
	p.push(part, how, 0)
}

// push appends a segment with explicit match mode and mark flags.
func (p *keyPath) push(part string, how match, marks mark) {
	// Pad earlier unflagged segments with zero marks.
	for len(p.marks) < len(p.parts) {
		p.marks = append(p.marks, 0)
	}
	p.parts, p.match, p.marks = append(p.parts, part), append(p.match, how), append(p.marks, marks)
}

// extend appends inner table-relative segments while preserving table context.
func (p *keyPath) extend(inner keyPath) {
	from := len(p.parts)
	for i, part := range inner.parts {
		p.push(part, inner.match[i], inner.marked(i))
	}
	if inner.table != nil {
		p.table, p.from, p.open = inner.table, from+inner.from, inner.open
	}
}

// clone returns a deep copy of p's slices.
func (p keyPath) clone() keyPath {
	out := p
	out.parts, out.match, out.marks = slices.Clone(p.parts), slices.Clone(p.match), slices.Clone(p.marks)
	return out
}

// marked returns the mark flags for segment i, or 0 if out of range.
func (p keyPath) marked(i int) mark {
	if i < 0 || i >= len(p.marks) {
		return 0
	}
	return p.marks[i]
}

// joinable reports whether segment i may combine with subsequent segments into a dotted key.
func (p keyPath) joinable(i int) bool {
	return p.marked(i)&joins != 0
}

// keepsEmpty reports whether an empty map for this table setting differs semantically from being absent (nullable or non-empty default).
func (s Setting) keepsEmpty() bool {
	held, _ := s.Default.(map[string]any)
	return s.Nullable || len(held) > 0
}

// run returns the maximum number of consecutive joinable segments starting at i (at least 1).
func (p keyPath) run(i int) int {
	n := 0
	for i+n < len(p.parts) && p.joinable(i+n) {
		n++
	}
	return max(n, 1)
}

// answer resolves segments starting at i via find, preferring the longest matching joinable dotted prefix over the single segment.
func (p keyPath) answer(i int, find func(name string, how match) (string, bool)) (string, int, bool) {
	for n := p.run(i); n > 1; n-- {
		if name, ok := find(strings.Join(p.parts[i:i+n], "."), p.match[i]); ok {
			return name, n, true
		}
	}
	name, ok := find(p.parts[i], p.match[i])
	return name, 1, ok
}

// merged returns a copy of p with n segments starting at i fused into one dotted segment, recomputing table field rules if applicable.
func (p keyPath) merged(i, n int) keyPath {
	out := keyPath{table: p.table, from: p.from, open: p.open}
	out.parts = slices.Concat(p.parts[:i], []string{strings.Join(p.parts[i:i+n], ".")}, p.parts[i+n:])
	out.match = slices.Concat(p.match[:i], p.match[i:i+1], p.match[i+n:])
	// Clear joins on the fused segment to prevent re-merging.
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
	// Recompute inner table rules because trailing segments shift relative to the fused entry name.
	if again := p.table.inside(joinKey(out.parts[p.from:]), p.open); len(again.parts) == len(out.parts)-p.from {
		copy(out.parts[p.from:], again.parts)
		copy(out.match[p.from:], again.match)
		copy(out.marks[p.from:], again.marks)
	}
	return out
}

// coveredBy reports whether lock prefixes p, supporting fused dotted segments.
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

// registered builds a spelled keyPath for a declared key.
func registered(key string) keyPath {
	var path keyPath
	for _, part := range splitKey(key) {
		path.add(part, spelled)
	}
	return path
}

// splitKey splits key on unescaped dots, unescaping "\." into "." while preserving other backslashes.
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

// cutKey splits key at the first unescaped dot, unescaping "\." in the head segment. Returns ok=false if single-segment.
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

// joinKey formats parts into a dot-separated key string with literal dots escaped as "\.".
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

// escaped escapes dots in name as "\." for use in dotted key strings.
func escaped(name string) string {
	return strings.ReplaceAll(name, ".", `\.`)
}

// Parts splits a dotted key path into segments, unescaping "\." into literal dots.
func Parts(key string) []string {
	return splitKey(key)
}

// Cut splits a dotted key path at the first unescaped dot, unescaping "\." in the head segment while keeping the remainder escaped.
func Cut(key string) (string, string, bool) {
	return cutKey(key)
}

// Escape escapes literal dots in name as "\." so it stays a single segment in a key path.
func Escape(name string) string {
	return escaped(name)
}

// same compares a and b according to match mode how.
func same(a, b string, how match) bool {
	return a == b || how != exact && strings.EqualFold(a, b)
}

// below reports whether key lies under prefix according to match mode how.
func below(key, prefix string, how match) bool {
	return len(key) > len(prefix) && key[len(prefix)] == '.' && same(key[:len(prefix)], prefix, how)
}

// pick selects the matching entry from names (preferring exact matches, then case-insensitive lexicographically first when allowed).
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

// pickIn returns the matching map key in m according to match mode how.
func pickIn(m map[string]any, part string, how match) (string, bool) {
	if _, ok := m[part]; ok || how == exact {
		return part, ok
	}
	return pick(slices.Collect(maps.Keys(m)), part, how)
}

// walkTree traverses path through tree, fusing dotted keys, indexing lists by 0-based integers, and optionally appending visited names.
// Returns the resolved path, the final node (or last reached node if missing), and whether the full path existed.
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

// reached holds the result of traversing a keyPath through a settings tree.
type reached struct {
	// Resolved path with any fused dotted keys collapsed into single segments.
	path keyPath
	// Matched key names (or stringified indices) traversed so far.
	names []string
	// Terminal value if found, or the node where traversal stopped.
	node  any
	found bool
}

func walked(tree any, path keyPath) reached {
	r := reached{names: []string{}}
	r.path, r.node, r.found = walkTree(tree, path, &r.names)
	return r
}

// lookup retrieves the value at path in tree, returning false if absent.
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

// joined returns path with any existing dotted map keys fused into single segments.
func joined(tree map[string]any, path keyPath) keyPath {
	path, _, _ = walkTree(tree, path, nil)
	return path
}

// resolve returns path with fused dotted keys and loose-matched segments resolved to the tree's stored key spellings.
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

// numbered parses a non-negative base-10 sequence index, clamping integer overflow to math.MaxInt.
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

// item validates and returns the 0-based list index at segment i for a sequence of length count.
func (p keyPath) item(count, i int) (int, error) {
	at, ok := numbered(p.parts[i])
	switch {
	case !ok:
		return 0, fmt.Errorf("%s is a list, so %s cannot be written there. Use a 0-based item index.",
			joinKey(p.parts[:i]), p.String())
	case at >= count:
		return 0, fmt.Errorf("%s has %s, so item %s is out of range.", joinKey(p.parts[:i]), strs.Count(count, "item"), p.parts[i])
	}
	return at, nil
}

// shadowed returns an existing dotted key starting with part + "." that would shadow a newly created nested map for part, or "".
func shadowed(names []string, part string, how match) string {
	for _, name := range names {
		if below(name, part, how) {
			return name
		}
	}
	return ""
}

// PhantomError indicates a write would create a nested map shadowed by an existing dotted key.
type PhantomError struct{ Key, Part, Held string }

func (e *PhantomError) Error() string {
	return fmt.Sprintf(`Cannot write %s because it would create %s next to %s (a dotted key), which key lookups would shadow. `+
		`Escape dots in key names with a backslash, such as %s.`, e.Key, e.Part, e.Held, escaped(e.Held))
}

// copied returns a deep copy of nested maps and slices.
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

// plain recursively converts map[any]any YAML maps into string-keyed map[string]any maps.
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

// KeyName validates a user-entered entry or group key segment, rejecting empty names and unescaped dots.
func KeyName(name string) error {
	switch {
	case strings.TrimSpace(name) == "":
		return errors.New("Enter a name.")
	case strings.Contains(name, "."):
		return errors.New(`Names cannot contain dots. Use a dash or underscore instead, or escape literal dots with \. in key paths.`)
	}
	return nil
}

// writableKey validates that path does not contain empty segments.
func writableKey(path keyPath) error {
	if len(path.parts) == 0 || slices.Contains(path.parts, "") {
		return fmt.Errorf("%q is not a valid setting key. Check for a leading dot, trailing dot, or consecutive dots.", path.String())
	}
	return nil
}

// finder resolves sections and settings across fixed and lazy dynamic registrants.
type finder struct {
	values      *Config
	registrants []Registrant
	// Fixed sections in registration order with key index.
	fixed     *index
	fixedOnly bool
	moving    []Section
	made      bool
	// Dynamic sections generated per registrant (nil for fixed registrants).
	madeBy [][]Section
	// built tracks registrants with Sections already computed for single-key lookups on this finder.
	built []bool
	// Indexed dynamic sections for snapshot lookups once initialized.
	movingIndex *index
	// Snapshot section and store caches shared across a read batch, or nil for uncached lookups.
	of, stood *keeps
	// Coordinates lazy publication of dynamic sections back to the initiating batch lookup.
	later *handed
}

// Atomically publishes initialized dynamic sections to lookups created during section construction.
type handed struct {
	look atomic.Pointer[finder]
}

// made returns the published finder snapshot, or nil if initialization has not completed.
func (h *handed) made() *finder {
	if h == nil {
		return nil
	}
	return h.look.Load()
}

// lookup returns a finder scoped to c's active snapshot, read batch, or fresh index.
func (c *Config) lookup() *finder {
	// Share dynamic sections created within the active read batch across cloned lookups.
	if c.look != nil {
		look := *c.look
		if made := look.later.made(); !look.made && made != nil {
			look.moving, look.madeBy, look.movingIndex, look.made = made.moving, made.madeBy, made.movingIndex, true
		}
		return &look
	}
	// Once dynamic sections finish initializing, expose them to readers passed to dynamic registrants.
	if made := c.handed.made(); made != nil {
		look := *made
		look.values = c
		return &look
	}
	return c.indexedSnapshot().finder(c)
}

// madeLook returns the initialized dynamic-section finder if available, or nil.
func (c *Config) madeLook() *finder {
	switch {
	case c.look == nil:
		return c.handed.made()
	case c.look.made:
		return c.look
	}
	return c.look.later.made()
}

// planner returns a finder for key planning (restricted to fixed sections while dynamic sections are initializing).
func (c *Config) planner() *finder {
	f := c.lookup()
	f.fixedOnly = c.making
	return f
}

// movingSections lazily initializes and caches dynamic sections on first access.
func (f *finder) movingSections() []Section {
	// Skip dynamic sections while fixedOnly is active during section construction.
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
	// Publish completed dynamic sections once all registrants finish building.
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
		// Publish sections without snapshot state so callers retain their own caches.
		made := *f
		made.fixedOnly, made.of, made.stood, made.later = false, nil, nil, nil
		after.look.CompareAndSwap(nil, &made)
	}
	return f.moving
}

// movingFor returns dynamic sections relevant to key, skipping Scoped registrants with non-matching prefixes.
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

// sections returns all fixed and dynamic sections bound to values.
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

// sectionOf returns the profile-bound Section at index at in x, memoized for the active read batch.
func (f *finder) sectionOf(x *index, at int) Section {
	section := x.sections[at]
	if x.profiled != nil && !x.profiled[at] {
		return section
	}
	return keep(f.of, placeOf{in: x, at: at}, func() Section { return section.of(f.values) })
}

// placeOf identifies a section slot within an index.
type placeOf struct {
	in *index
	at int
}

// setting looks up key and its enclosing section, preferring exact matches before canonicalized matches.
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

// settingOnly finds the setting registered under key without cloning its entire Section slice.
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

// section looks up a section by key, preferring exact matches before canonicalized matches.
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

// index maps registered sections and settings by exact and case-folded keys for fast key lookup.
type index struct {
	sections []Section
	// Whether each section contains settings that vary by profile.
	profiled []bool
	// Section indices keyed by exact and case-folded keys in registration order.
	sectionAt, sectionFolded map[string][]int
	// Setting coordinates keyed by exact and case-folded keys in registration order.
	settingAt, settingFolded map[string][]spot
	// Section indices keyed by case-folded ancestor prefixes.
	beneath map[string][]int
}

// spot identifies a setting by its section and setting slice indices.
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

// setting finds the first setting matching key with match mode how, returning false if not found.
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

// section finds the first section matching key with match mode how, returning false if not found.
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

// near returns indexed sections on the ancestor path or under key (or all sections when key is "").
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

// near filters sections to those on the ancestor path or under key (or all sections when key is "").
func near(sections []Section, key string) []Section {
	var out []Section
	for _, section := range sections {
		if nearby(section.Key, key) {
			out = append(out, section)
		}
	}
	return out
}

// nearby reports whether section matches key, is an ancestor of key, or is beneath key (always true if key is "").
func nearby(section, key string) bool {
	return key == "" || same(section, key, spelled) || below(section, key, spelled) || below(key, section, spelled)
}

// folded returns the case-folded form of key matching strings.EqualFold.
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

// under locates an enclosing table setting for key and returns it along with the relative sub-key.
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

// path parses key into a keyPath using declared schemas for settings, sections, and table entries.
// Escaped dots ("\. ") stay literal, while unescaped dotted segments retain joins so existing dotted keys can fuse.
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
	// Stop checking registered sections once an escaped-dot segment is reached.
	for n := 1; n <= len(path.parts) && !strings.Contains(path.parts[n-1], "."); n++ {
		section, ok := f.section(strings.Join(path.parts[:n], "."))
		if !ok {
			break
		}
		path.parts[n-1], path.match[n-1], path.marks[n-1] = section.Key[strings.LastIndex(section.Key, ".")+1:], spelled, 0
	}
	return path
}

// asName returns joins unless part already contains a literal dot from "\.".
func asName(part string) mark {
	if strings.Contains(part, ".") {
		return 0
	}
	return joins
}

// inside parses a table-relative sub-key into a keyPath with entry, field, and group matching rules.
// Entry names match strictly unless IgnoreCase is set, declared fields match case-insensitively and normalize to declared spelling,
// and empty entries/tables marked stays are preserved on removal.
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
				// Treats a dotted-field prefix group as a nested entry specification.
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

// fields returns the entry's declared field settings, or nil if e is nil.
func (e *Entry) fields() []Setting {
	if e == nil {
		return nil
	}
	return e.Fields
}

// single returns the sole unnamed field for a scalar-entry table, or false if the entry has named fields or none.
func (e *Entry) single() (Setting, bool) {
	if e == nil || len(e.Fields) != 1 || e.Fields[0].Key != "" {
		return Setting{}, false
	}
	return e.Fields[0], true
}

// field looks up a top-level named field on e case-insensitively, excluding dotted group fields.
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

// group looks up a dotted field group matching name on e, returning its declared prefix and sub-entry fields.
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

// Declared looks up a declared field or field group matching name on e, returning a synthetic table Setting when matched as a group.
func (e *Entry) Declared(name string) (part Setting, group bool, ok bool) {
	if field, found := e.field(name); found {
		return field, false, true
	}
	if head, fields, found := e.group(name); found {
		return Setting{Key: head, Title: head, Default: map[string]any{}, Entry: fields}, true, true
	}
	return Setting{}, false, false
}

// dig extracts the value at table-relative key rest from a table value, returning nil if missing.
func (s Setting) dig(value any, rest string) any {
	table, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	found, _ := lookup(table, s.inside(rest, false))
	return found
}

// declared represents a node in the settings schema tree with its declared children and optional setting metadata.
type declared struct {
	below   map[string]*declared
	setting *Setting
	// Requires exact-case matching (used for user-chosen names of dynamic child sections).
	exact bool
}

// schema builds the declared-key tree from fixed and dynamic sections.
// Dynamic sections under Parent mark added segment names as exact-case.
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

// declare inserts section and its settings into d, marking segments at index >= own as exact-case.
func (d *declared) declare(section Section, own int) {
	d.at(section.Key, own)
	for i := range section.Settings {
		setting := section.Settings[i]
		d.at(setting.Key, -1).setting = &setting
	}
}

// at returns or creates the schema node at dotted key, marking segments at index >= own as exact-case.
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

// child resolves name against declared children under d, returning the canonical spelling and child node (or name and nil if undeclared).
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

// entry returns the combined schema for a table entry, merging dynamic child section fields with table field declarations.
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

// entryOf builds a declared schema node from an Entry definition, placing dotted group fields under nested group nodes.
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
		// Dotted group fields sit under a group node that only declares child keys.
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

// caseless reports whether d is an IgnoreCase table setting.
func (d *declared) caseless() bool {
	return d != nil && d.setting != nil && d.setting.Kind() == Table && d.setting.Entry != nil && d.setting.Entry.IgnoreCase
}

// step advances down one segment in the declared schema tree.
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

// walk traverses parts down the declared schema tree.
func (d *declared) walk(parts []string) *declared {
	node := d
	for _, part := range parts {
		node = node.step(part)
	}
	return node
}

// record returns the declared schema for List setting elements, or nil for non-list nodes.
func (d *declared) record() *declared {
	if d == nil || d.setting == nil || d.setting.Kind() != List {
		return nil
	}
	return entryOf(d.setting.Entry)
}

// canon recursively normalizes declared key spellings in value and merges duplicate spellings,
// preferring an existing canonical key or otherwise the first sorted key. Entry and group key names stay verbatim.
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

// merged recursively combines two map values while preserving keys from winner on conflicts.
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

// overlay applies managed pin overrides on top of value, merging nested maps and matching IgnoreCase table entries case-insensitively.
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

// related returns fixed and optionally dynamic sections near key.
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

// place returns the declared schema node at path, initializing dynamic sections only if fixed sections leave it unresolved.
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

// defaultAt returns the default value at path (setting value, table sub-value, or map of child defaults under a section key),
// or nil if none is declared.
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

// schema builds the full declared schema tree across fixed and active sections.
func (f *finder) schema() *declared {
	fixed, moving := f.related("", !f.fixedOnly)
	return schema(fixed, moving)
}
