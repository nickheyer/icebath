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

// index has the data derived from a listing, computed once each time the settings are read or a change is saved. Drawing a row, counting
// a section or finding a setting then uses a lookup and never walks every setting. A menu draws its rows on every frame that moves, and
// the listing has thousands of settings
type index struct {
	// rev is the listing revision, which grows on each rebuild. Every cache built from the settings compares its own revision with rev
	rev uint64
	// screensAt is the app screen change count at the last rebuild, because the pickers and the area pages come from the screens
	screensAt uint64
	// where maps each setting key to the setting position in the full list
	where map[string]int
	// besides maps each listed setting key to the setting keys that its picker shows beside it as one choice
	besides map[string][]string
	// placed maps each section key to the settings that a user changes on the section page, in service order
	placed map[string][]*configv1.Setting
	// within maps each section key to every setting in that section
	within map[string][]*configv1.Setting
	// entryFields maps a key start to the fields for one table entry. The key start is the table key, a dot, the entry name and a dot
	entryFields map[string][]*configv1.Setting
	// under maps each section key to the sections listed under that section, and counted maps it to the sections with settings that count
	// toward its totals
	under, counted map[string][]*configv1.Section
	// areaBy maps every listed section key to the area that contains the section, or to nil when the section has no area
	areaBy map[string]*configv1.Section
	// shownBy maps each area key to the sections that the area screen shows directly, and customBy maps it to the settings that the area
	// page changes with a custom view
	shownBy  map[string][]*configv1.Section
	customBy map[string][]*configv1.Setting
	// commands maps each area key to the slash commands and aliases that open the area screen
	commands map[string][]string
	// totals maps each section key to the count of settings on the section page and the pages under it, and changes maps it to how many of
	// those settings differ from their defaults
	totals, changes map[string]int
	// founds maps each base key to the rows that a search finds under that base
	founds map[string][]row
}

// reindex rebuilds the index from the service listing. It runs each time the settings are read, a change is saved or the app screens
// change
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
		// A field is listed under every key start that may identify an entry in its table. The fields for an entry are then exactly the
		// fields with keys that start with the table key, a dot, the entry name and a dot, even when the entry name has dots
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

// sync rebuilds the listing when the app screens changed since the last rebuild, for example when an extension added a screen with a picker
// or an area page. It then sends the current areas to the kit
func (s *settings) sync() {
	if s.loaded && s.screensAt != s.kit.Changes() {
		s.reindex()
		s.tell()
	}
}

// climb returns the area that contains a section: the section itself when it is an area, otherwise the nearest area above it, or nil when
// the section has no area. The walk stops after len(sections)+1 steps, so sections that list each other as parents cannot loop forever
func (s *settings) climb(section *configv1.Section) *configv1.Section {
	steps := len(s.sections) + 1
	for at := section; at != nil && steps > 0; at, steps = s.section(s.up(at)), steps-1 {
		if at.GetArea() {
			return at
		}
	}
	return nil
}

// besideOf returns the other setting keys that the setting picker shows beside the setting as one choice
func (s *settings) besideOf(setting *configv1.Setting) []string {
	picker, ok := s.picker(setting)
	if !ok || picker.Beside == nil {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(picker.Beside(setting.GetKey())), func(key string) bool { return key == setting.GetKey() })
}

// live reports whether the row for the setting may change while the settings stay unchanged. That happens when the picker for its kind
// formats its value from data that only the picker knows, for example the provider names that it read
func (s *settings) live(setting *configv1.Setting) bool {
	picker, ok := s.picker(setting)
	return ok && picker.Shown != nil
}

// rowID distinguishes one list row from every other row in that list by the exact section, advanced section, setting and action pointers
type rowID struct {
	section, advanced *configv1.Section
	setting           *configv1.Setting
	act               *action
}

func idOfRow(r row) rowID {
	return rowID{section: r.section, advanced: r.advanced, setting: r.setting, act: r.act}
}

// drawnRow caches what one list drew for one row: its cells, the words that a search reads for the row, and its detail. Each part is made
// once and returned as the same value while the settings, the key bindings and the theme stay unchanged
type drawnRow struct {
	cells []string
	// words has the lowercase words that a search reads for the row besides its cells. pagesAt is the pages revision when the words were
	// made, because the words for an area follow its pages
	words   string
	worded  bool
	pagesAt uint64
	// detail has the row's detail lines, and facts has its facts
	detail   []string
	detailed bool
	facts    []render.Fact
	factsOK  bool
}

// drawn caches what one list drew for its rows. A row's cells, words and detail are made once for the last settings read, the current key
// bindings and the current theme. A list with thousands of search results then costs one lookup per row to draw again. While every row
// is unchanged, table returns the same rows slice, which the list treats as unchanged and skips
type drawn struct {
	// make returns the cells for a row in this list
	make func(r row) []string
	rev  uint64
	keys uint64
	look theme.ID
	rows map[rowID]*drawnRow
	// pagesAt is the pages revision for the cached page rows. fresh drops page rows from an older revision, because each pages reading
	// makes its rows again
	pagesAt uint64
	last    [][]string
}

// fresh drops every cached row after the settings are read again, a key binding changes or the theme changes. It drops only the page rows
// inside the areas after the pages change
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

// cells returns the cells for the row. For a setting with a value that its picker formats, the cells are made on every call, because only
// the picker knows when the text changes. The cached cells are returned while the new cells match them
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

// words returns the lowercase words that a search reads for the row besides its cells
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

// current returns the row entry with its cells made first, because a picker that formats a value differently also changes the detail.
func (d *drawn) current(s *settings, r row) *drawnRow {
	d.fresh(s)
	d.cells(s, r)
	return d.entry(r)
}

// table returns the list rows for the given rows, in order. It returns the slice from the previous call again while every row still has
// the same cells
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

// sameCells reports whether two cell rows are the same cells at the same memory address
func sameCells(a, b []string) bool {
	return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0])
}

// sameRow reports whether two rows show the same thing: the same section, the same setting, or actions with the same ID or title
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

// samePages reports whether two page readings for an area return the same pages
func samePages(a, b []tui.Page) bool {
	return slices.EqualFunc(a, b, func(x, y tui.Page) bool {
		return x.Title == y.Title && x.About == y.About && x.Words == y.Words && x.Argument == y.Argument && slices.Equal(x.Trail, y.Trail) &&
			slices.Equal(x.Keys, y.Keys)
	})
}

// parsed caches the decoded value for a YAML text and decodes again only after the text changes. A view asks on every draw and for every
// row, and decoding YAML each time is slow. Every caller shares the returned value, so no caller may change it in place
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

// parsedList caches the items for a YAML list text and reads them again only after the text changes. Every caller shares the returned
// items, so a caller that changes the items must change a copy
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
