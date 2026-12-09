package app

import (
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Rows gives a page option rows to show among its own rows: the settings from the service, drawn and changed the same way that Settings
// draws and changes them
type Rows struct{ s *settings }

// NewRows returns the option rows for the profile on a page. Their controls open over the hub. The rows are empty until Load reads them
func NewRows(kit *tui.Kit, hub *cards.Hub, service configv1connect.ConfigServiceClient, profile string) *Rows {
	return &Rows{s: newSettings(kit, service, profile).on(hub)}
}

// Alone opens the control for the setting at key on its own over the window, without the settings menu under it. Esc closes it and returns
// to the window. A toast reports each saved value.
func Alone(kit *tui.Kit, service configv1connect.ConfigServiceClient, profile, key string) tea.Cmd {
	rows := NewRows(kit, nil, service, profile)
	return rows.Load(func() tea.Cmd {
		setting := rows.Setting(key)
		switch {
		case rows.Err() != nil:
			// The failed reading already raised its own toast.
			return nil
		case setting == nil:
			return wm.Notify("There is no setting "+key+". Search /settings for it.", wm.Warn)
		}
		return rows.Change(setting)
	})
}

// Load reads the settings again, refreshes the lists that watch them, then runs then. Then runs after the reading ends whether or not the
// settings could be read, so a page that waits for its option rows never waits permanently: a reading that failed raises a toast with the
// reason, Err reports the failure to the page, and the rows stay as they were last read. A page's first load is its opening, which changed
// nothing yet, so Ready answers it and shows the settings that another page read a moment ago immediately.
func (r *Rows) Load(then func() tea.Cmd) tea.Cmd {
	if !r.s.opened {
		return r.Ready(then)
	}
	return r.reload(then)
}

// reload reads the settings again for the page, even when they are already known
func (r *Rows) reload(then func() tea.Cmd) tea.Cmd {
	r.s.opened = true
	return r.s.await(asked{by: r.s, then: then, always: true})
}

// settled is how long a page that only opens uses the settings from the last reading without reading them again first
const settled = 3 * time.Second

// Ready makes the settings ready for a page while it opens, then runs then. When the settings are already known, the then callback runs
// without a reading and the page shows them without a wait. A background reading follows only when the last reading is older than
// settled, and the lists that watch the settings follow that reading. So a series of pages built while the cursor moves through a menu
// reads the settings once, not once per page. When the settings are unknown, or after a failed reading, Ready reads the settings first,
// like Load. A page that changed something that the settings reflect reads them with Load, which always reads
func (r *Rows) Ready(then func() tea.Cmd) tea.Cmd {
	s := r.s
	if !s.loaded || s.err != nil {
		return r.reload(then)
	}
	s.opened = true
	var cmds []tea.Cmd
	if time.Since(s.readAt) > settled {
		cmds = append(cmds, s.read(nil))
	}
	if then != nil {
		// The then callback runs after the page finishes opening, the same way it runs after a reading, and never during the opening
		cmds = append(cmds, tui.Async(func() func() tea.Cmd { return then }))
	}
	return tea.Batch(cmds...)
}

// Err returns why the last settings reading failed, or nil after a successful reading
func (r *Rows) Err() error { return r.s.err }

// Version returns a count that grows each time the settings are read, a setting change is saved or the screens that format setting values
// change. A page that caches rows built from settings uses this count as the cache key, and builds the rows again only after the count
// grows. The picker for a value may format it differently while the count stays the same, because only the picker knows when its text
// changes. So a page that shows such a value asks Cells for it each time
func (r *Rows) Version() uint64 {
	r.s.sync()
	return r.s.rev
}

// Loaded reports whether a settings reading has ended, either with the settings or with an error
func (r *Rows) Loaded() bool { return r.s.loaded }

// Watch adds a list that refreshes whenever the settings are read or a setting is saved
func (r *Rows) Watch(view *cards.List) { r.s.views.Add(view) }

func (r *Rows) Setting(key string) *configv1.Setting { return r.s.find(key) }

// Section returns the settings that a user changes on the section page, split into everyday settings and the settings behind Advanced.
// It leaves out Custom and Internal settings
func (r *Rows) Section(key string) (everyday, advanced []*configv1.Setting) {
	r.s.sync()
	own, rare := r.s.own(key)
	return settingsOf(own), settingsOf(rare)
}

func (r *Rows) Cells(setting *configv1.Setting) []string {
	return r.s.cells(row{setting: r.s.current(setting)})
}

// Detail returns the lines that a list shows under its rows about the setting, the way Settings shows them.
func (r *Rows) Detail(setting *configv1.Setting) []string {
	return r.s.detail(row{setting: r.s.current(setting)})
}

// Facts returns the setting's labeled values for a list's Facts, the way Settings shows them. A nil setting, such as a row that is not a
// setting, has no facts.
func (r *Rows) Facts(setting *configv1.Setting) []render.Fact {
	return r.s.facts(row{setting: r.s.current(setting)})
}

func (r *Rows) Hints(setting *configv1.Setting) []wm.Hint {
	return r.s.hints([]row{{setting: r.s.current(setting)}}, 0)
}

func (r *Rows) Change(setting *configv1.Setting) tea.Cmd { return r.s.change(r.s.current(setting)) }

func (r *Rows) Reset(list *cards.List, setting *configv1.Setting) tea.Cmd {
	return r.s.reset(list, r.s.current(setting))
}

// Advanced returns the cells for the row that opens the advanced settings in a section, and a function that opens their list. It returns
// false when the section has too few advanced settings to put behind a row
func (r *Rows) Advanced(section string) (cells []string, open func() tea.Cmd, ok bool) {
	at := r.s.section(section)
	if at == nil || !r.s.apart(section) {
		return nil, nil, false
	}
	return r.s.cells(row{advanced: at}), func() tea.Cmd { return r.s.advanced(at) }, true
}

// Info returns the section for the key from the service listing, with its title and the other fields that the service sets. It returns nil
// before the settings are read or when no section has that key
func (r *Rows) Info(key string) *configv1.Section { return r.s.section(key) }

// Entry returns the settings for one entry in a table of things. They are its declared fields, each keyed below the entry and with the
// entry value for that field. Cells, Detail, Hints, Change and Reset accept them like any other setting, and a field reset returns the
// entry to its behavior without that field. Entry splits them into everyday fields and the fields behind Advanced, and leaves the fields
// in its groups to EntryGroup
func (r *Rows) Entry(table, name string) (everyday, advanced []*configv1.Setting) {
	r.s.sync()
	own, rare := r.s.fields(table, name)
	return settingsOf(own), settingsOf(rare)
}

// EntryGroups returns the group names for the declared fields in one table entry, in field declaration order. Each group has its own page,
// for example the sign-in fields for the entry
func (r *Rows) EntryGroups(table, name string) []string {
	r.s.sync()
	return r.s.entryGroups(table, name)
}

// EntryGroup returns the settings for one field group in a table entry, the same way Entry returns the entry fields: the everyday fields
// and the fields behind Advanced
func (r *Rows) EntryGroup(table, name, group string) (everyday, advanced []*configv1.Setting) {
	r.s.sync()
	own, rare := r.s.fields(table, name, group)
	return settingsOf(own), settingsOf(rare)
}

// EntryAdvanced returns the cells for the row that opens the advanced fields in one table entry, and a function that opens their list. It
// returns false when the entry has too few advanced fields to put behind a row
func (r *Rows) EntryAdvanced(table, name string) (cells []string, open func() tea.Cmd, ok bool) {
	return r.s.entryAdvanced(table, name)
}

// Own returns the settings in only one section, for example for a page inside an area. It leaves out the settings from other sections
// folded into the same area, and the leave keys that the page shows in its own rows. It splits the settings into everyday settings and
// the settings behind Advanced. It also leaves out Custom and Internal settings and the keys that a picker shows beside its setting,
// because the row for that setting covers them
func (r *Rows) Own(section string, leave ...string) (everyday, advanced []*configv1.Setting) {
	r.s.sync()
	own, rare := r.s.mine(section, leave, false)
	return settingsOf(own), settingsOf(rare)
}

// OwnAdvanced returns the cells for the row that opens the advanced settings in only one section, and a function that opens their list.
// It leaves out the same keys as Own. It returns false when the section has too few advanced settings to put behind a row. Typing in the
// list searches those settings
func (r *Rows) OwnAdvanced(section string, leave ...string) (cells []string, open func() tea.Cmd, ok bool) {
	return r.s.ownAdvanced(section, leave, false)
}

// OwnCovered is Own for the page that a picker opens. The keys that the picker shows beside its setting, which Own leaves to the setting
// row, get their own rows here. The caller passes the picker setting in leave when the page has its own row for that setting
func (r *Rows) OwnCovered(section string, leave ...string) (everyday, advanced []*configv1.Setting) {
	r.s.sync()
	own, rare := r.s.mine(section, leave, true)
	return settingsOf(own), settingsOf(rare)
}

// OwnCoveredAdvanced is OwnAdvanced for the page that a picker opens. Like OwnCovered, it includes the keys that the picker covers
func (r *Rows) OwnCoveredAdvanced(section string, leave ...string) (cells []string, open func() tea.Cmd, ok bool) {
	return r.s.ownAdvanced(section, leave, true)
}

// AdvancedOf returns the cells for a row that opens advanced settings that a page gathers itself, for example the settings for a service
// with its own key beside them, and a function that opens their list. The list uses key as its key and "Advanced <of> settings" as its
// description. It returns false while there are too few settings to go behind a row (fewer than three, or no everyday settings beside
// them), so the page shows them in place. The list calls advanced again on each paint
func (r *Rows) AdvancedOf(key, of string, everyday []*configv1.Setting, advanced func() []*configv1.Setting) (cells []string, open func() tea.Cmd, ok bool) {
	rare := r.s.rowsOf(advanced())
	if !apart(r.s.rowsOf(everyday), rare) {
		return nil, nil, false
	}
	about := "Advanced " + of + " settings"
	return r.s.advancedCells(rare), func() tea.Cmd {
		return r.s.hub.Push(r.s.list("Advanced", key, about, func(bool) []row { return r.s.rowsOf(advanced()) }))
	}, true
}

// rowsOf returns a row for each setting, with the setting from the last reading
func (s *settings) rowsOf(settings []*configv1.Setting) []row {
	rows := make([]row, len(settings))
	for i, setting := range settings {
		rows[i] = row{setting: s.current(setting)}
	}
	return rows
}

// settingsOf returns the setting for each row
func settingsOf(rows []row) []*configv1.Setting {
	out := make([]*configv1.Setting, len(rows))
	for i, r := range rows {
		out[i] = r.setting
	}
	return out
}

// name returns the row name. When a list mixes rows from several sections, the name follows the trail of sections above the row
func (s *settings) name(r row) string {
	t := s.kit.Env.Theme
	name := ""
	switch {
	case r.setting != nil:
		name = r.setting.GetTitle()
	case r.section != nil:
		name = r.section.GetTitle()
	case r.advanced != nil:
		name = "Advanced"
	case r.act != nil:
		name = r.act.title
	}
	if len(r.trail) == 0 {
		return name
	}
	sep := " " + t.Glyphs.Forward + " "
	return render.Dim(strings.Join(r.trail, sep)+sep, t) + name
}

// wordsOf returns the words that a search reads for a row besides the cells it shows: the trail, the title, description and help, the key,
// the variables that set it and its value, plus the same words for each setting that its row covers
func (s *settings) wordsOf(r row) string {
	switch {
	case r.setting != nil:
		words := []string{strings.Join(r.trail, " ")}
		for _, setting := range s.group(r.setting) {
			words = append(words, setting.GetTitle(), setting.GetDescription(), setting.GetHelp(), setting.GetKey(), setting.GetShown())
			words = append(words, setting.GetEnv()...)
		}
		return strings.Join(words, " ")
	case r.section != nil:
		// A search finds a section by its own words: its description, and for an area the slash commands for its screen. A search also finds
		// an area with a screen as its page by the sections that the screen shows and the settings that it changes with custom views. It only
		// adds the titles that no page or setting row in the search shows, so each thing appears once, in its own row
		key := r.section.GetKey()
		words := []string{r.section.GetDescription()}
		if r.section.GetArea() {
			words = append(words, s.commands[key]...)
		}
		for _, inside := range s.shownBy[key] {
			if !s.rowed(key, inside.GetKey()) {
				words = append(words, inside.GetTitle())
			}
		}
		for _, setting := range s.customBy[key] {
			if !s.paged(key, setting.GetKey()) {
				words = append(words, setting.GetTitle())
			}
		}
		return strings.Join(words, " ")
	case r.act != nil:
		return strings.Join(append(slices.Clone(r.trail), r.act.about, r.act.words), " ")
	}
	return ""
}

// group returns the setting and every setting that its row covers, which its picker shows beside it as one choice
func (s *settings) group(setting *configv1.Setting) []*configv1.Setting {
	out := []*configv1.Setting{setting}
	for _, key := range s.beside(setting) {
		if other := s.find(key); other != nil {
			out = append(out, other)
		}
	}
	return out
}

// rowActions returns what enter, reset and reload do on the rows that a list shows
func (s *settings) rowActions(shown *[]row) map[string]func(*cards.List, int) tea.Cmd {
	return map[string]func(*cards.List, int) tea.Cmd{
		"hub.use": func(_ *cards.List, i int) tea.Cmd {
			switch r := (*shown)[i]; {
			case r.section != nil:
				return s.enter(r.section)
			case r.advanced != nil:
				return s.advanced(r.advanced)
			case r.act != nil:
				return r.act.run()
			default:
				return s.change(r.setting)
			}
		},
		"hub.remove": func(l *cards.List, i int) tea.Cmd {
			if setting := (*shown)[i].setting; setting != nil {
				return s.reset(l, setting)
			}
			return nil
		},
		"hub.refresh": func(*cards.List, int) tea.Cmd { return s.read(nil) },
	}
}

// reset asks the user before it returns the setting, and every setting that its row covers, to the defaults
func (s *settings) reset(l *cards.List, setting *configv1.Setting) tea.Cmd {
	if !s.yours(setting) {
		return nil
	}
	if setting.GetLocked() != "" {
		return s.fail(locked(setting))
	}
	text := "Reset " + setting.GetTitle() + "?"
	values := map[string]string{}
	for _, each := range s.group(setting) {
		values[each.GetKey()] = s.cleared(each)
	}
	l.Confirm(cards.Question{Text: text, Verb: "Reset"}, func() tea.Cmd {
		return s.keep(setting, values, nil, false, "Reset "+setting.GetTitle()+".", nil)
	})
	return nil
}

// yours reports whether the profile settings file has a value for the setting or for a setting that its row covers
func (s *settings) yours(setting *configv1.Setting) bool {
	if setting.GetSource() == configv1.Source_SOURCE_FILE {
		return true
	}
	for _, key := range s.beside(setting) {
		if other := s.find(key); other != nil && other.GetSource() == configv1.Source_SOURCE_FILE {
			return true
		}
	}
	return false
}

// differs reports whether the setting, or a setting that its row covers, differs from its default
func (s *settings) differs(setting *configv1.Setting) bool {
	if setting.GetSource() != configv1.Source_SOURCE_DEFAULT {
		return true
	}
	for _, key := range s.beside(setting) {
		if other := s.find(key); other != nil && other.GetSource() != configv1.Source_SOURCE_DEFAULT {
			return true
		}
	}
	return false
}

// hints returns the buttons for the row under the cursor: the enter action first, then reset for a changed value
func (s *settings) hints(shown []row, i int) []wm.Hint {
	if i < 0 || i >= len(shown) {
		return nil
	}
	r := shown[i]
	switch {
	case r.act != nil:
		return []wm.Hint{{Action: "hub.use", Label: r.act.verb}}
	case r.setting == nil:
		return []wm.Hint{{Action: "hub.use", Label: "open"}}
	}
	if r.setting.GetLocked() != "" {
		return []wm.Hint{{Label: "locked"}}
	}
	verb := "change"
	if _, picked := s.picker(r.setting); !picked && r.setting.GetKind() == configv1.Kind_KIND_TOGGLE {
		verb = "enable"
		if on, _ := decode(r.setting.GetValue()).(bool); on {
			verb = "disable"
		}
	}
	hints := []wm.Hint{{Action: "hub.use", Label: verb}}
	if s.yours(r.setting) {
		hints = append(hints, wm.Hint{Action: "hub.remove", Label: "reset"})
	}
	return hints
}

// list returns the list of one section's rows on the hub: each row's name and value, with the highlighted row explained below.
func (s *settings) list(title, key, _ string, rows func(searching bool) []row) *cards.List {
	var shown []row
	var list *cards.List
	// kept caches what the list drew for its rows until the settings are read again
	kept := &drawn{make: s.cells}
	list = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   title,
		Glyph:   s.kit.Env.Theme.Glyphs.Settings,
		Key:     key,
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Columns: Columns,
		Rows: func() [][]string {
			s.sync()
			shown = rows(list.Query() != "")
			return kept.table(s, shown)
		},
		Words: func(i int) string { return kept.words(s, shown[i]) },
		Detail: func(i int) []string {
			// An action row describes its action in its own value cell, which shows in full in the row or among the detail facts
			if shown[i].act != nil {
				return nil
			}
			return kept.detail(s, shown[i])
		},
		Facts:   func(i int) []render.Fact { return kept.facts(s, shown[i]) },
		Empty:   func() string { return tui.Waiting(s.loaded, s.err, "No settings yet.") },
		Free:    map[string]bool{"hub.refresh": true},
		Hints:   func(_ *cards.List, i int) []wm.Hint { return s.hints(shown, i) },
		Actions: s.rowActions(&shown),
	})
	list.ToggleDetail()
	s.views.Add(list)
	return list
}

// sectionList returns the list for a section: its everyday settings, the sections under it, then its advanced settings behind one row, or
// in place when they are few or when the section has no everyday settings. Typing searches the section and everything under it
func (s *settings) sectionList(section *configv1.Section) *cards.List {
	key := section.GetKey()
	return s.list(section.GetTitle(), "settings:"+key, section.GetDescription(), func(searching bool) []row {
		if searching {
			return s.found(key)
		}
		everyday, rare := s.own(key)
		rows := everyday
		apart := s.apart(key)
		if !apart {
			rows = append(rows, rare...)
		}
		rows = append(rows, s.children(key)...)
		if apart {
			rows = append(rows, row{advanced: section})
		}
		return rows
	})
}

// apart reports whether the advanced settings in a section go behind their own row
func (s *settings) apart(key string) bool { return apart(s.own(key)) }

// apart reports whether advanced settings go behind their own row: three or more of them beside at least one everyday setting
func apart(everyday, rare []row) bool { return len(rare) >= 3 && len(everyday) > 0 }

// enter opens a section over the hub
func (s *settings) enter(section *configv1.Section) tea.Cmd {
	return s.hub.Push(s.sectionList(section))
}

// advanced opens the advanced settings for a section over the hub
func (s *settings) advanced(section *configv1.Section) tea.Cmd {
	// Typing searches the section and everything under it
	return s.behind(section, "", func(searching bool) []row {
		if searching {
			return s.found(section.GetKey())
		}
		_, rare := s.own(section.GetKey())
		return rare
	})
}

// behind opens a list with advanced settings for a section over the hub. It reads the rows again on each paint and again while the user
// types a search. The tag distinguishes this list from other advanced settings lists for the same section
func (s *settings) behind(section *configv1.Section, tag string, rows func(searching bool) []row) tea.Cmd {
	about := "Advanced " + section.GetTitle() + " settings"
	return s.hub.Push(s.list("Advanced", "settings:"+section.GetKey()+tag+":advanced", about, rows))
}

// ownAdvanced returns the cells for the row that opens the advanced settings in only one section, and a function that opens their list.
// It leaves out the leave keys, and includes the keys that a picker covers when covered is true. Typing in the list searches its own rows
func (s *settings) ownAdvanced(key string, leave []string, covered bool) ([]string, func() tea.Cmd, bool) {
	at := s.section(key)
	own, rare := s.mine(key, leave, covered)
	if at == nil || !apart(own, rare) {
		return nil, nil, false
	}
	tag := ":own"
	if covered {
		tag = ":covered"
	}
	return s.advancedCells(rare), func() tea.Cmd {
		return s.behind(at, tag, func(bool) []row {
			_, rare := s.mine(key, leave, covered)
			return rare
		})
	}, true
}

// mine returns the settings in only one section without the leave keys, split into everyday settings and the settings marked advanced.
// When covered is true, the keys that a picker shows beside its setting get their own rows
func (s *settings) mine(key string, leave []string, covered bool) (everyday, rare []row) {
	for _, setting := range s.within[key] {
		shown := s.visible(setting) || covered && s.covered[setting.GetKey()] != "" && !setting.GetInternal() && !setting.GetCustom()
		switch {
		case !shown || slices.Contains(leave, setting.GetKey()):
		case setting.GetAdvanced():
			rare = append(rare, row{setting: setting})
		default:
			everyday = append(everyday, row{setting: setting})
		}
	}
	return everyday, rare
}

// advancedCells returns the cells for a row that opens advanced settings: its name, the mark for a row that opens, and the setting count
// with the changed count
func (s *settings) advancedCells(rare []row) []string {
	t := s.kit.Env.Theme
	return []string{"Advanced", render.Dim(t.Glyphs.Forward, t), render.Dim(s.tally(rare), t)}
}

// place returns the key for the section with the page that lists the setting: its own section, or the area that receives the settings from
// its section
func (s *settings) place(setting *configv1.Setting) string {
	if section := s.section(setting.GetSection()); section != nil && section.GetInto() != "" {
		return section.GetInto()
	}
	return setting.GetSection()
}

// own returns the settings that a user changes on a section page, split into everyday settings and the settings marked advanced
func (s *settings) own(key string) (everyday, rare []row) {
	for _, setting := range s.placed[key] {
		if setting.GetAdvanced() {
			rare = append(rare, row{setting: setting})
		} else {
			everyday = append(everyday, row{setting: setting})
		}
	}
	return everyday, rare
}

// children returns the rows for the sections under the parent that have something to change, in server order. An area does not appear as
// a row under the section above it, a section with settings that go into an area has no row at all, and neither does a section that the
// area screen shows. A child section without subsections and with only one setting shows that setting directly instead of opening a
// single-setting pane.
func (s *settings) children(parent string) []row {
	var rows []row
	for _, section := range s.under[parent] {
		if section.GetInto() != "" || s.theirs(section) || !s.holds(section.GetKey()) {
			continue
		}
		if single, ok := s.singleSetting(section.GetKey()); ok {
			rows = append(rows, row{setting: single})
			continue
		}
		rows = append(rows, row{section: section})
	}
	return rows
}

// singleSetting reports whether a non-screened section has no visible subsections and exactly one visible setting.
func (s *settings) singleSetting(key string) (*configv1.Setting, bool) {
	if s.screened[key] {
		return nil, false
	}
	for _, child := range s.under[key] {
		if child.GetInto() == "" && !s.theirs(child) && s.holds(child.GetKey()) {
			return nil, false
		}
	}
	everyday, rare := s.own(key)
	if len(everyday)+len(rare) != 1 {
		return nil, false
	}
	if len(everyday) == 1 {
		return everyday[0].setting, true
	}
	return rare[0].setting, true
}

// found returns every section and setting under the base, or the full tree when base is empty, each with the trail of sections between the
// base and the row. A section that the area screen shows has no separate row. A search finds its settings one by one under the section
// titles above it
func (s *settings) found(base string) []row {
	if rows, gathered := s.founds[base]; gathered {
		return rows
	}
	// Every row in a section has the same section trail, so the walk runs once per section
	type way struct {
		trail []string
		under bool
	}
	ways := map[string]way{}
	within := func(key string) ([]string, bool) {
		if had, walked := ways[key]; walked {
			return had.trail, had.under
		}
		var trail []string
		under, steps := base == "", len(s.sections)+1
		for at := s.section(key); at != nil && steps > 0; at, steps = s.section(s.up(at)), steps-1 {
			if at.GetKey() == base {
				under = true
				break
			}
			if at.GetInto() == "" {
				trail = append([]string{at.GetTitle()}, trail...)
			}
		}
		ways[key] = way{trail: trail, under: under}
		return trail, under
	}
	var rows []row
	for _, section := range s.sections {
		if section.GetInto() != "" || section.GetKey() == base || s.theirs(section) || !s.holds(section.GetKey()) {
			continue
		}
		if !section.GetArea() {
			if _, inlined := s.singleSetting(section.GetKey()); inlined {
				continue
			}
		}
		if trail, ok := within(s.up(section)); ok {
			rows = append(rows, row{section: section, trail: trail})
		}
	}
	for _, setting := range s.all {
		if !s.visible(setting) {
			continue
		}
		if trail, ok := within(setting.GetSection()); ok {
			rows = append(rows, row{setting: setting, trail: trail})
		}
	}
	// The rows stay cached for the last settings reading and every list that searches under the base shares them, so no caller may change
	// them in place
	rows = slices.Clip(rows)
	if s.founds != nil {
		s.founds[base] = rows
	}
	return rows
}

// theirs reports whether the section sits under an area with a screen as its page, which shows the section. No menu list has a row for
// such a section
func (s *settings) theirs(section *configv1.Section) bool {
	area := s.areaOf(section)
	return area != nil && area.GetKey() != section.GetKey() && s.mounted(area.GetKey())
}

// visible reports whether a setting gets its own row that a user changes here. A setting does not get a row when icebath keeps it for
// itself, when its area page changes it with a custom view, when a picker shows it beside another setting as one choice, or when it is a
// field for one table entry, which the entry page shows
func (s *settings) visible(setting *configv1.Setting) bool {
	return !setting.GetInternal() && !setting.GetCustom() && s.covered[setting.GetKey()] == "" && setting.GetEntryOf() == ""
}

// fields returns the declared fields for one table entry as separate settings, split into everyday fields and the fields marked advanced.
// Without a group, it returns the entry fields outside any group. With a group path, it returns only the fields directly inside that
// group, for example the sign-in fields
func (s *settings) fields(table, name string, group ...string) (everyday, rare []row) {
	start := strings.Join(append([]string{table, name}, group...), ".") + "."
	for _, setting := range s.entryFields[start] {
		switch {
		// When the picker for one field shows a second field beside it, both share one row, like section settings. A group field is a row
		// on the group page
		case setting.GetEntryOf() != table || setting.GetInternal() || setting.GetCustom() || s.covered[setting.GetKey()] != "":
		case strings.Contains(strings.TrimPrefix(setting.GetKey(), start), "."):
		case setting.GetAdvanced():
			rare = append(rare, row{setting: setting})
		default:
			everyday = append(everyday, row{setting: setting})
		}
	}
	return everyday, rare
}

// entryGroups returns the group names for the fields in one table entry, or for the subgroups under the group path, in the order that their
// first fields appear
func (s *settings) entryGroups(table, name string, group ...string) []string {
	start := strings.Join(append([]string{table, name}, group...), ".") + "."
	var out []string
	for _, setting := range s.entryFields[start] {
		if setting.GetEntryOf() != table || setting.GetInternal() {
			continue
		}
		if head, _, grouped := strings.Cut(strings.TrimPrefix(setting.GetKey(), start), "."); grouped && !slices.Contains(out, head) {
			out = append(out, head)
		}
	}
	return out
}

// allFields returns a row for every declared field in one table entry, including the fields in its groups
func (s *settings) allFields(table, name string) []row {
	var out []row
	for _, setting := range s.entryFields[table+"."+name+"."] {
		if setting.GetEntryOf() == table && !setting.GetInternal() && !setting.GetCustom() && s.covered[setting.GetKey()] == "" {
			out = append(out, row{setting: setting})
		}
	}
	return out
}

// holds reports whether the section or a section under it has a setting to change, or has a page made for it
func (s *settings) holds(key string) bool {
	return s.totals[key] > 0 || s.mounted(key)
}

// count returns the number of setting rows on the section page and the pages under it, and how many of them differ from their defaults.
// The counts come from the last settings reading
func (s *settings) count(key string) (total, changed int) {
	return s.totals[key], s.changes[key]
}

// changed returns how many settings in the section and the sections under it differ from their defaults
func (s *settings) changed(key string) int {
	return s.changes[key]
}

// cells returns a section row's cells: its name, the mark for a changed value or for a row that opens, and its whole value or what it
// opens.
func (s *settings) cells(r row) []string {
	t := s.kit.Env.Theme
	opens := render.Dim(t.Glyphs.Forward, t)
	switch {
	case r.section != nil:
		return []string{s.name(r), opens, render.Dim(s.inside(r.section.GetKey(), false), t)}
	case r.advanced != nil:
		return []string{s.name(r), opens, render.Dim(s.inside(r.advanced.GetKey(), true), t)}
	case r.act != nil:
		return []string{s.name(r), opens, render.Dim(r.act.about, t)}
	}
	return []string{s.name(r), "", s.value(r.setting)}
}

// inside returns what a row that opens a section says is inside: how many settings, and how many of them were changed. For a section's
// advanced settings, only those count. A page without its own settings to count shows nothing in its row, and the detail pane shows its
// description.
func (s *settings) inside(key string, advanced bool) string {
	if advanced {
		_, rare := s.own(key)
		return s.tally(rare)
	}
	total, changed := s.count(key)
	if total == 0 {
		return ""
	}
	return counted(total, changed)
}

// tally returns how many settings the rows show and how many of them were changed
func (s *settings) tally(rows []row) string {
	changed := 0
	for _, r := range rows {
		if s.differs(r.setting) {
			changed++
		}
	}
	return counted(len(rows), changed)
}

// counted returns a settings count in words, followed by the changed count when any setting changed
func counted(total, changed int) string {
	said := strs.Count(total, "setting")
	if changed > 0 {
		said += ", " + strconv.Itoa(changed) + " changed"
	}
	return said
}

// value returns a setting's whole value for its row, followed by its first tag: its picker's words, otherwise the server's text. A list of
// text items shows every item. The value is empty when it refers to an unset variable. When the row has no room for the value, the list
// shows it in the detail pane.
func (s *settings) value(setting *configv1.Setting) string {
	shown := s.shown(setting)
	// A list of records shows the server's text, its record count, because records are not text items
	if items := list(setting.GetValue()); setting.GetKind() == configv1.Kind_KIND_LIST && !recorded(setting) && len(items) > 0 {
		for i := range items {
			items[i] = s.itemWords(setting, items[i])
		}
		shown = strings.Join(items, ", ")
	}
	if setting.GetVariable() != "" && setting.GetSource() != configv1.Source_SOURCE_ENVIRONMENT {
		shown = ""
	}
	// One tag after the value, the first of them, dim and never cutting the value
	if tags := s.tags(setting); len(tags) > 0 {
		tag := render.Dim(tags[0], s.kit.Env.Theme)
		if shown != "" {
			tag = render.Dim(" · ", s.kit.Env.Theme) + tag
		}
		shown += tag
	}
	return shown
}

// tags returns words that describe the state for a setting value, in priority order: invalid for a written value that the setting cannot
// accept, locked, the environment variable behind it, restart when a change applies only after a restart, changed, and the source that an
// unset value follows
func (s *settings) tags(setting *configv1.Setting) []string {
	var tags []string
	if setting.GetInvalid() {
		tags = append(tags, "invalid")
	}
	switch {
	case setting.GetLocked() != "" || setting.GetSource() == configv1.Source_SOURCE_MANAGED:
		tags = append(tags, "locked")
	case setting.GetVariable() != "":
		tags = append(tags, "env "+setting.GetVariable())
	}
	switch setting.GetApply() {
	case configv1.Apply_APPLY_RESTART:
		tags = append(tags, "restart")
	}
	if s.yours(setting) {
		tags = append(tags, "changed")
	}
	if from := setting.GetFrom(); from != "" {
		tags = append(tags, from)
	}
	return tags
}

// shown returns the value in words: the text from the picker for its kind, otherwise the server text
func (s *settings) shown(setting *configv1.Setting) string {
	// A picker words one value. A list's items are worded one by one
	if picker, ok := s.picker(setting); ok && picker.Shown != nil && setting.GetKind() != configv1.Kind_KIND_LIST {
		if said := picker.Shown(s.ask(setting)); said != "" {
			return said
		}
	}
	return setting.GetShown()
}

// locked returns why a setting cannot be changed here, with the refusal text verbatim
func locked(setting *configv1.Setting) string {
	return setting.GetTitle() + " can't be changed here. " + setting.GetLocked()
}

// applies returns when a setting change takes effect if no tag covers it: from the next message or in new sessions. Otherwise it is empty.
func applies(setting *configv1.Setting) string {
	switch setting.GetApply() {
	case configv1.Apply_APPLY_NEXT_MESSAGE:
		return "Takes effect from your next message"
	case configv1.Apply_APPLY_NEW_SESSIONS:
		return "Takes effect in new sessions"
	}
	return ""
}

// detail returns the lines under the list about the highlighted row, separated cleanly by block.
func (s *settings) detail(r row) []string {
	t := s.kit.Env.Theme
	switch {
	case r.section != nil:
		return opening(r.section.GetDescription())
	case r.advanced != nil, r.act != nil:
		return nil
	}
	setting := r.setting
	var about, help, notes []string
	if desc := setting.GetDescription(); desc != "" {
		about = []string{desc}
	}
	if extra := setting.GetHelp(); extra != "" && extra != setting.GetDescription() {
		help = []string{extra}
	}
	if skill := setting.GetSkill(); skill != "" {
		notes = append(notes, "The "+skill+" skill prompts for this.")
	}
	if why := setting.GetLocked(); why != "" {
		notes = append(notes, render.Warm(why, t))
	}
	return render.Blocks(about, help, notes)
}

// facts returns a setting row's labeled values for the detail pane: its default when changed, command, and environment variables when set.
func (s *settings) facts(r row) []render.Fact {
	setting := r.setting
	if setting == nil {
		return nil
	}
	var facts []render.Fact
	if shown := setting.GetDefaultShown(); !setting.GetSecret() && shown != setting.GetShown() {
		facts = append(facts, render.Fact{Label: "Default", Value: shown})
	}
	if slash := setting.GetSlash(); slash != "" {
		facts = append(facts, render.Fact{Label: "Command", Value: "/" + slash})
	}
	var keys, variables []string
	for _, each := range s.group(setting) {
		keys = append(keys, each.GetKey())
		variables = append(variables, each.GetEnv()...)
	}
	if len(variables) > 0 {
		label := "Variable"
		if len(variables) > 1 {
			label = "Variables"
		}
		facts = append(facts, render.Fact{Label: label, Value: strings.Join(variables, ", ")})
	}
	if setting.GetAdvanced() && len(keys) > 0 {
		label := "Config key"
		if len(keys) > 1 {
			label = "Config keys"
		}
		facts = append(facts, render.Fact{Label: label, Value: strings.Join(keys, ", ")})
	}
	return facts
}

// global reports whether the section settings are stored once and shared by every profile
func (s *settings) global(key string) bool {
	for at := s.section(key); at != nil; at = s.section(at.GetParent()) {
		if at.GetGlobal() {
			return true
		}
	}
	return false
}

// paged reports whether a page inside the area shows the setting at the key, so a search finds it as that page
func (s *settings) paged(area, key string) bool {
	return slices.ContainsFunc(s.pages[area], func(page tui.Page) bool { return page.Shows(key) })
}

// rowed reports whether a search finds the contents of a section inside the area as separate rows: a page inside the area that shows the
// section, or its settings one by one
func (s *settings) rowed(area, section string) bool {
	inside := strings.ToLower(section) + "."
	for _, page := range s.pages[area] {
		for _, key := range page.Keys {
			key = strings.ToLower(key)
			if strings.HasPrefix(key, inside) || strings.HasSuffix(key, ".") && strings.HasPrefix(inside, key) {
				return true
			}
		}
	}
	at := s.section(section)
	if at == nil {
		return false
	}
	// A page or a setting row that carries the section's own title stands for it, such as the page Terminal windows or the option Key proxy
	title := strings.ToLower(at.GetTitle())
	if slices.ContainsFunc(s.pages[area], func(page tui.Page) bool { return strings.ToLower(page.Title) == title }) {
		return true
	}
	if slices.ContainsFunc(s.within[section], func(setting *configv1.Setting) bool {
		return s.visible(setting) && strings.ToLower(setting.GetTitle()) == title
	}) {
		return true
	}
	// Its settings show its title before theirs only when it is not folded into the section above it
	return at.GetInto() == "" && slices.ContainsFunc(s.within[section], s.visible)
}
