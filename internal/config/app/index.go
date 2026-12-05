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

// What is worked out of a listing once each time the settings are read or a change is kept, so that drawing a row, counting a section or
// finding a setting looks it up and never walks every setting: a menu draws its rows on every frame that moves, and there are thousands
// of settings
type index struct {
	// Revision of the listing, moving each time it is worked out again: everything kept of the settings is kept by it
	rev uint64
	// Count of the changes to the screens of the app the listing was worked out at, as the pickers and the pages of areas come from them
	screensAt uint64
	// Place of each setting among all of them, by its key
	where map[string]int
	// Keys of the settings its picker keeps beside each setting as one choice, by its key, held for every setting listed
	besides map[string][]string
	// Settings a user changes on the page of each section, by the key of the section, in the order the service lists them
	placed map[string][]*configv1.Setting
	// Every setting of each section, by the key of the section
	within map[string][]*configv1.Setting
	// Fields of each entry of each table, by the start of their keys: the key of the table, the name of the entry and a dot after each
	entryFields map[string][]*configv1.Setting
	// Sections listed under each section, and those whose settings count into it, by its key
	under, counted map[string][]*configv1.Section
	// Area each section belongs to, by the key of the section, held for every section listed: nil for a section of no area
	areaBy map[string]*configv1.Section
	// Sections each area's screen shows itself and the settings its page changes with a view of its own, by the key of the area
	shownBy  map[string][]*configv1.Section
	customBy map[string][]*configv1.Setting
	// Names the commands of the screen of each area answer to, by the key of the area
	commands map[string][]string
	// Settings on the page of each section and the sections under it, and how many of them differ from their defaults, by its key
	totals, changes map[string]int
	// Everything a search finds under each base, by the key of the base
	founds map[string][]row
}

// Works out of what the service listed everything the rows are drawn from. Run each time the settings are read, a change is kept or the
// screens of the app changed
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
		// A field is listed under every start of its key that names an entry of its table, so the fields of an entry are those whose keys
		// start with the key of the table, the name of the entry and a dot, whatever dots the name holds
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

// Works the listing out again once the screens of the app changed since it was, such as when an extension brought a screen with a picker
// or the page of an area, and tells the kit the areas as they are then
func (s *settings) sync() {
	if s.loaded && s.screensAt != s.kit.Changes() {
		s.reindex()
		s.tell()
	}
}

// Area a section belongs to as its place among the sections says, nil for none: the section itself when it is an area, otherwise the area
// above it. No walk goes on past as many steps as there are sections, so sections that name each other as parents end it
func (s *settings) climb(section *configv1.Section) *configv1.Section {
	steps := len(s.sections) + 1
	for at := section; at != nil && steps > 0; at, steps = s.section(s.up(at)), steps-1 {
		if at.GetArea() {
			return at
		}
	}
	return nil
}

// Keys of the settings its picker keeps beside the setting as one choice, asked of the picker
func (s *settings) besideOf(setting *configv1.Setting) []string {
	picker, ok := s.picker(setting)
	if !ok || picker.Beside == nil {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(picker.Beside(setting.GetKey())), func(key string) bool { return key == setting.GetKey() })
}

// Whether what a row of the setting shows may change while the settings stay as read: the picker of its kind words its value, from what
// only the picker knows, such as the names of providers it read
func (s *settings) live(setting *configv1.Setting) bool {
	picker, ok := s.picker(setting)
	return ok && picker.Shown != nil
}

// What tells a row of one list apart from every other row of that list, by the very section, setting or act it is of
type rowID struct {
	section, advanced *configv1.Section
	setting           *configv1.Setting
	act               *action
}

func idOfRow(r row) rowID {
	return rowID{section: r.section, advanced: r.advanced, setting: r.setting, act: r.act}
}

// What one list drew of one row: its cells, the words a search reads of it and its detail, each made once and handed back as the very
// ones while the settings, the keys and the theme stay as they were
type drawnRow struct {
	cells []string
	// Lower case words a search reads of the row besides its cells, and the revision of the pages they were made at, which the words of
	// an area follow
	words   string
	worded  bool
	pagesAt uint64
	// detail has the row's detail lines, and facts has its facts
	detail   []string
	detailed bool
	facts    []render.Fact
	factsOK  bool
}

// What one list drew of its rows. A row's cells, words and detail are made once for the settings as last read, the keys as bound and the
// theme worn, so a list of the thousands of rows a search finds costs a lookup a row to draw again. And the rows are handed back as the
// very rows they were while every one of them is, which the list takes as rows that did not change and does nothing more
type drawn struct {
	// Cells of a row as this list shows them
	make func(r row) []string
	rev  uint64
	keys uint64
	look theme.ID
	rows map[rowID]*drawnRow
	// Revision of the pages the rows of pages are of: those of an older one are let go of, as each reading of the pages makes its rows
	// again
	pagesAt uint64
	last    [][]string
}

// Lets go of what was drawn once the settings were read again, a key was bound otherwise or another theme is worn, and of the rows of the
// pages inside the areas once those were read otherwise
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

// Cells of the row. Those of a setting whose value its picker words are made each time, as only the picker knows when it words the value
// otherwise, and kept as the very cells while they read the same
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

// Lower case words a search reads of the row besides its cells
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

// current returns the row's entry with its cells made first, because a picker that words a value differently now changes the detail too.
func (d *drawn) current(s *settings, r row) *drawnRow {
	d.fresh(s)
	d.cells(s, r)
	return d.entry(r)
}

// Rows of the list for the rows given, in their order: the very rows handed back before while each of them is the very row it was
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

// Whether two rows of cells are the very same cells, kept at the same place
func sameCells(a, b []string) bool {
	return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0])
}

// Whether two rows are of the same thing: the same section, the same setting, or acts that do the same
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

// Whether two readings of the pages inside an area say the same pages
func samePages(a, b []tui.Page) bool {
	return slices.EqualFunc(a, b, func(x, y tui.Page) bool {
		return x.Title == y.Title && x.About == y.About && x.Words == y.Words && x.Argument == y.Argument && slices.Equal(x.Trail, y.Trail) &&
			slices.Equal(x.Keys, y.Keys)
	})
}

// What a value written in YAML holds, read again only once the text of the value changed: a view asks on every draw and for every row, and
// reading YAML each time is slow. What it hands back is shared by everyone who asks, so no one changes it in place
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

// Items of a list written in YAML as text, read again only once the text of the value changed. What it hands back is shared by everyone
// who asks, so whoever changes the items changes a copy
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
