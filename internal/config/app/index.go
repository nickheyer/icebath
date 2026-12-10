package app

import (
	"cmp"
	"slices"
	"strings"

	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// index caches precomputed lookups for the current settings listing so scrolling and search remain fast.
type index struct {
	// rev increments on every rebuild so UI caches can detect stale data.
	rev uint64
	// screensAt tracks screen registry changes that affect pickers and custom area views.
	screensAt uint64
	// where maps each setting key to its index in listing.all.
	where map[string]int
	// besides maps a setting key to related setting keys edited alongside it in the same picker.
	besides map[string][]string
	// placed maps section keys to their editable settings in service order.
	placed map[string][]*configv1.Setting
	// within maps section keys to all settings belonging to that section.
	within map[string][]*configv1.Setting
	// entryFields maps "<table_key>.<entry_name>." prefixes to declared table entry fields.
	entryFields map[string][]*configv1.Setting
	// under maps parent section keys to child sections; counted includes only non-area nested sections counted toward totals.
	under, counted map[string][]*configv1.Section
	// areaBy maps each section key to its enclosing area section (or nil if none).
	areaBy map[string]*configv1.Section
	// shownBy maps area keys to direct inline subsections; customBy maps area keys to custom-view settings.
	shownBy  map[string][]*configv1.Section
	customBy map[string][]*configv1.Setting
	// commands maps area keys to slash commands and aliases opening that area screen.
	commands map[string][]string
	// totals and changes map section keys to total and modified setting counts (including subsections).
	totals, changes map[string]int
	// founds caches search row results keyed by base scope key.
	founds map[string][]row
}

// reindex rebuilds index structures from the latest service listing and screen registrations.
func (s *settings) reindex() {
	l := s.listing
	l.rev++
	l.byKey = make(map[string]*configv1.Section, len(l.sections))
	for _, section := range l.sections {
		l.byKey[section.GetKey()] = section
	}
	l.where = make(map[string]int, len(l.all))
	for i, setting := range l.all {
		if _, listed := l.where[setting.GetKey()]; !listed {
			l.where[setting.GetKey()] = i
		}
	}
	l.screened, l.commands = map[string]bool{}, map[string][]string{}
	for _, screen := range s.kit.Screens() {
		if screen.Area != "" {
			l.screened[screen.Area] = true
			l.commands[screen.Area] = append(append(l.commands[screen.Area], screen.Slash...), screen.Aliases...)
		}
	}
	l.besides = make(map[string][]string, len(l.all))
	l.covered = map[string]string{}
	for _, setting := range l.all {
		keys := s.besideOf(setting)
		l.besides[setting.GetKey()] = keys
		for _, key := range keys {
			l.covered[key] = setting.GetKey()
		}
	}
	l.placed, l.within, l.entryFields = map[string][]*configv1.Setting{}, map[string][]*configv1.Setting{}, map[string][]*configv1.Setting{}
	for _, setting := range l.all {
		l.within[setting.GetSection()] = append(l.within[setting.GetSection()], setting)
		// Index entry fields under every prefix matching "<table_key>.<entry_name>." (even when entry names contain dots).
		if start := setting.GetEntryOf() + "."; start != "." && strings.HasPrefix(setting.GetKey(), start) {
			key := setting.GetKey()
			for at := len(start); at < len(key); at++ {
				if key[at] == '.' {
					l.entryFields[key[:at+1]] = append(l.entryFields[key[:at+1]], setting)
				}
			}
		}
		if s.visible(setting) {
			l.placed[s.place(setting)] = append(l.placed[s.place(setting)], setting)
		}
	}
	l.under, l.counted = map[string][]*configv1.Section{}, map[string][]*configv1.Section{}
	l.areaBy = make(map[string]*configv1.Section, len(l.sections))
	for _, section := range l.sections {
		l.under[s.up(section)] = append(l.under[s.up(section)], section)
		if section.GetInto() == "" && !section.GetArea() {
			l.counted[section.GetParent()] = append(l.counted[section.GetParent()], section)
		}
		l.areaBy[section.GetKey()] = s.climb(section)
	}
	l.shownBy, l.customBy = map[string][]*configv1.Section{}, map[string][]*configv1.Setting{}
	for _, section := range l.sections {
		if s.theirs(section) {
			area := l.areaBy[section.GetKey()].GetKey()
			l.shownBy[area] = append(l.shownBy[area], section)
		}
	}
	for _, setting := range l.all {
		if setting.GetCustom() && !setting.GetInternal() {
			area := l.areaBy[setting.GetSection()].GetKey()
			l.customBy[area] = append(l.customBy[area], setting)
		}
	}
	l.totals, l.changes = map[string]int{}, map[string]int{}
	seen := map[string]bool{}
	var count func(key string) (total, changed int)
	count = func(key string) (total, changed int) {
		if seen[key] {
			return l.totals[key], l.changes[key]
		}
		seen[key] = true
		for _, setting := range l.placed[key] {
			total++
			if s.differs(setting) {
				changed++
			}
		}
		for _, section := range l.counted[key] {
			inside, differing := count(section.GetKey())
			total, changed = total+inside, changed+differing
		}
		l.totals[key], l.changes[key] = total, changed
		return total, changed
	}
	for _, section := range l.sections {
		count(section.GetKey())
	}
	for key := range l.placed {
		count(key)
	}
	for key := range l.counted {
		count(key)
	}
	l.founds = map[string][]row{}
}

// sync rebuilds the index when screen registrations change and pushes updated area lists to the kit.
func (s *settings) sync() {
	if s.loaded && s.screensAt != s.kit.Changes() {
		s.reindex()
		s.tell()
	}
}

// climb returns the enclosing area section for section (or nil if none), guarding against parent cycles.
func (s *settings) climb(section *configv1.Section) *configv1.Section {
	steps := len(s.sections) + 1
	for at := section; at != nil && steps > 0; at, steps = s.section(s.up(at)), steps-1 {
		if at.GetArea() {
			return at
		}
	}
	return nil
}

// besideOf returns sibling setting keys grouped with setting by its picker.
func (s *settings) besideOf(setting *configv1.Setting) []string {
	picker, ok := s.picker(setting)
	if !ok || picker.Beside == nil {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(picker.Beside(setting.GetKey())), func(key string) bool { return key == setting.GetKey() })
}

// live reports whether setting uses a picker with dynamic Shown formatting that may update independently of config revisions.
func (s *settings) live(setting *configv1.Setting) bool {
	picker, ok := s.picker(setting)
	return ok && picker.Shown != nil
}

// rowID uniquely identifies a settings list row by its backing proto or action pointer.
type rowID struct {
	section, advanced *configv1.Section
	setting           *configv1.Setting
	act               *action
}

func idOfRow(r row) rowID {
	return rowID{section: r.section, advanced: r.advanced, setting: r.setting, act: r.act}
}

// drawnRow caches rendered cells, searchable keywords, detail lines, and facts for a single list row.
type drawnRow struct {
	cells []string
	// Lowercase searchable keywords and associated pages revision for area rows.
	words   string
	worded  bool
	pagesAt uint64
	// Cached detail lines and facts panel entries.
	detail   []string
	detailed bool
	facts    []render.Fact
	factsOK  bool
}

// drawn caches rendered row slices keyed by rowID across frames while revision, keybindings, and theme stay unchanged.
type drawn struct {
	// Cell builder callback for a row.
	make func(r row) []string
	rev  uint64
	keys uint64
	look theme.ID
	rows map[rowID]*drawnRow
	// Tracks pages revision so area action rows refresh when subpages change.
	pagesAt uint64
	last    [][]string
}

// fresh invalidates cached rows when listing revision, keybindings, or theme changes, or drops action rows when pages change.
func (d *drawn) fresh(s *settings) {
	rev, keys, look := s.rev, s.kit.Env.Keys.Version(), s.kit.Env.Theme.ID()
	if d.rows == nil || d.rev != rev || d.keys != keys || d.look != look {
		d.rev, d.keys, d.look, d.pagesAt, d.rows = rev, keys, look, s.pagesRev, map[rowID]*drawnRow{}
		return
	}
	if d.pagesAt != s.pagesRev {
		d.pagesAt = s.pagesRev
		for id := range d.rows {
			if id.act != nil {
				delete(d.rows, id)
			}
		}
	}
}

func (d *drawn) entry(r row) *drawnRow {
	id := idOfRow(r)
	e := d.rows[id]
	if e == nil {
		e = &drawnRow{}
		d.rows[id] = e
	}
	return e
}

// cells returns cached row cells (re-evaluating live picker rows on each call).
func (d *drawn) cells(s *settings, r row) []string {
	e := d.entry(r)
	if e.cells != nil && (r.setting == nil || !s.live(r.setting)) {
		return e.cells
	}
	cells := d.make(r)
	if e.cells != nil && slices.Equal(cells, e.cells) {
		return e.cells
	}
	e.cells, e.detailed, e.factsOK = cells, false, false
	return cells
}

// words returns lowercase search keywords for row r.
func (d *drawn) words(s *settings, r row) string {
	d.fresh(s)
	e := d.entry(r)
	if !e.worded || r.section != nil && e.pagesAt != s.pagesRev {
		e.words, e.worded, e.pagesAt = strings.ToLower(s.wordsOf(r)), true, s.pagesRev
	}
	return e.words
}

// detail returns the lines under the list about the row.
func (d *drawn) detail(s *settings, r row) []string {
	e := d.current(s, r)
	if !e.detailed {
		e.detail, e.detailed = s.detail(r), true
	}
	return e.detail
}

// facts returns the row's facts under the list.
func (d *drawn) facts(s *settings, r row) []render.Fact {
	e := d.current(s, r)
	if !e.factsOK {
		e.facts, e.factsOK = s.facts(r), true
	}
	return e.facts
}

// current ensures cells for row r are computed before reading detail or facts (for live picker rows).
func (d *drawn) current(s *settings, r row) *drawnRow {
	d.fresh(s)
	d.cells(s, r)
	return d.entry(r)
}

// table returns the cell matrix for rows, reusing the previous slice when no row changed.
func (d *drawn) table(s *settings, rows []row) [][]string {
	d.fresh(s)
	var out [][]string
	for i, r := range rows {
		cells := d.cells(s, r)
		if out == nil && len(d.last) == len(rows) && sameCells(cells, d.last[i]) {
			continue
		}
		if out == nil {
			out = make([][]string, len(rows))
			copy(out, d.last[:min(i, len(d.last))])
		}
		out[i] = cells
	}
	if out == nil && len(d.last) == len(rows) {
		return d.last
	}
	d.last = out
	return out
}

// sameCells reports whether two cell slices share the same backing array header.
func sameCells(a, b []string) bool {
	return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0])
}

// sameRow reports whether two rows represent the same section, setting, or action.
func sameRow(a, b row) bool {
	switch {
	case a.section != nil || b.section != nil:
		return a.section != nil && b.section != nil && a.section.GetKey() == b.section.GetKey()
	case a.setting != nil || b.setting != nil:
		return a.setting != nil && b.setting != nil && a.setting.GetKey() == b.setting.GetKey()
	case a.act != nil && b.act != nil:
		return cmp.Or(a.act.id, a.act.title) == cmp.Or(b.act.id, b.act.title)
	}
	return false
}

// samePages reports whether two area page slices have identical metadata.
func samePages(a, b []tui.Page) bool {
	return slices.EqualFunc(a, b, func(x, y tui.Page) bool {
		return x.Title == y.Title && x.About == y.About && x.Words == y.Words && x.Argument == y.Argument && slices.Equal(x.Trail, y.Trail) &&
			slices.Equal(x.Keys, y.Keys)
	})
}

// parsed caches the decoded YAML value for text; callers must treat the returned value as read-only.
type parsed struct {
	ok    bool
	text  string
	value any
}

func (p *parsed) of(text string) any {
	if !p.ok || p.text != text {
		p.value, p.text, p.ok = decode(text), text, true
	}
	return p.value
}

// parsedList caches parsed string slices for YAML list text; callers must copy before mutating.
type parsedList struct {
	ok    bool
	text  string
	items []string
}

func (p *parsedList) of(text string) []string {
	if !p.ok || p.text != text {
		p.items, p.text, p.ok = list(text), text, true
	}
	return p.items
}
