package app

import (
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Rows renders service settings as option rows on any page, matching the Settings menu UI.
type Rows struct{ s *settings }

// NewRows returns option rows for the active profile. Controls open over the hub, and rows stay empty until Load fetches them.
func NewRows(kit *tui.Kit, hub *cards.Hub, service configv1connect.ConfigServiceClient, profile string) *Rows {
	return &Rows{s: newSettings(kit, service, profile).on(hub)}
}

// Alone opens the control for key directly without the Settings menu. Esc closes it, and a toast reports each saved change.
func Alone(kit *tui.Kit, service configv1connect.ConfigServiceClient, profile, key string) tea.Cmd {
	rows := NewRows(kit, nil, service, profile)
	return rows.Load(func() tea.Cmd {
		setting := rows.Setting(key)
		switch {
		case rows.Err() != nil:
			// The failed reading already raised its own toast.
			return nil
		case setting == nil:
			return wm.Notify("Setting "+key+" was not found. Search /settings for it.", wm.Warn)
		}
		return rows.Change(setting)
	})
}

// Load reloads settings, refreshes watching lists, and runs then once the read completes or fails.
// Failed reads show a toast, populate Err, and keep previous rows. For initial opens that changed nothing, Ready shows cached settings immediately.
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

// settled is how long an opening page reuses the most recent read without refreshing first.
const settled = 3 * time.Second

// Ready prepares settings for an opening page and runs then.
// When settings are already loaded, then runs immediately and refreshes only in the background if the last read is older than settled.
// If settings are missing or the previous read failed, Ready loads first like Load.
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
		// Run then after opening finishes, matching post-read behavior, rather than mid-open.
		cmds = append(cmds, tui.Async(func() func() tea.Cmd { return then }))
	}
	return tea.Batch(cmds...)
}

// Err returns the error from the last read, or nil on success.
func (r *Rows) Err() error { return r.s.err }

// Version returns a revision counter incremented on each read, save, or formatter change.
// Pages use it as a cache key for row lists, though dynamic pickers still require calling Cells on each draw.
func (r *Rows) Version() uint64 {
	r.s.sync()
	return r.s.rev
}

// Loaded reports whether a settings read has completed with either data or an error.
func (r *Rows) Loaded() bool { return r.s.loaded }

// Watch registers a list to refresh on every settings read or save.
func (r *Rows) Watch(view *cards.List) { r.s.views.Add(view) }

func (r *Rows) Setting(key string) *configv1.Setting { return r.s.find(key) }

// Section splits editable settings in a section into standard and advanced lists, omitting Custom and Internal settings.
func (r *Rows) Section(key string) (everyday, advanced []*configv1.Setting) {
	r.s.sync()
	own, rare := r.s.own(key)
	return settingsOf(own), settingsOf(rare)
}

func (r *Rows) Cells(setting *configv1.Setting) []string {
	return r.s.cells(row{setting: r.s.current(setting)})
}

// Detail returns the detail lines shown below list rows for a setting.
func (r *Rows) Detail(setting *configv1.Setting) []string {
	return r.s.detail(row{setting: r.s.current(setting)})
}

// Facts returns labeled key-value metadata for a setting, or nil when setting is nil.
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

// Advanced returns cells and an opener for the Advanced row in a section, or false if too few advanced settings exist.
func (r *Rows) Advanced(section string) (cells []string, open func() tea.Cmd, ok bool) {
	at := r.s.section(section)
	if at == nil || !r.s.apart(section) {
		return nil, nil, false
	}
	return r.s.cells(row{advanced: at}), func() tea.Cmd { return r.s.advanced(at) }, true
}

// Info returns the section metadata for key, or nil before loading or when no section matches.
func (r *Rows) Info(key string) *configv1.Section { return r.s.section(key) }

// Entry returns declared fields for one table entry as standard and advanced rows, excluding fields belonging to EntryGroup.
// Each field carries the entry key path and supports Cells, Detail, Hints, Change, and Reset.
func (r *Rows) Entry(table, name string) (everyday, advanced []*configv1.Setting) {
	r.s.sync()
	own, rare := r.s.fields(table, name)
	return settingsOf(own), settingsOf(rare)
}

// EntryGroups returns group names for a table entry's declared fields in declaration order.
func (r *Rows) EntryGroups(table, name string) []string {
	r.s.sync()
	return r.s.entryGroups(table, name)
}

// EntryGroup returns standard and advanced rows for one field group in a table entry.
func (r *Rows) EntryGroup(table, name, group string) (everyday, advanced []*configv1.Setting) {
	r.s.sync()
	own, rare := r.s.fields(table, name, group)
	return settingsOf(own), settingsOf(rare)
}

// EntryAdvanced returns cells and an opener for the Advanced row in a table entry, or false if too few advanced fields exist.
func (r *Rows) EntryAdvanced(table, name string) (cells []string, open func() tea.Cmd, ok bool) {
	return r.s.entryAdvanced(table, name)
}

// Own returns standard and advanced settings solely for section, excluding folded subsections, leave keys, Custom/Internal settings, and covered picker keys.
func (r *Rows) Own(section string, leave ...string) (everyday, advanced []*configv1.Setting) {
	r.s.sync()
	own, rare := r.s.mine(section, leave, false)
	return settingsOf(own), settingsOf(rare)
}

// OwnAdvanced returns cells and a searchable opener for the Advanced row in Own, or false if too few advanced settings exist.
func (r *Rows) OwnAdvanced(section string, leave ...string) (cells []string, open func() tea.Cmd, ok bool) {
	return r.s.ownAdvanced(section, leave, false)
}

// OwnCovered behaves like Own for picker subpages, including covered keys alongside the picker.
// Pass the picker key in leave if the subpage renders that setting separately.
func (r *Rows) OwnCovered(section string, leave ...string) (everyday, advanced []*configv1.Setting) {
	r.s.sync()
	own, rare := r.s.mine(section, leave, true)
	return settingsOf(own), settingsOf(rare)
}

// OwnCoveredAdvanced behaves like OwnAdvanced for picker subpages, including covered keys.
func (r *Rows) OwnCoveredAdvanced(section string, leave ...string) (cells []string, open func() tea.Cmd, ok bool) {
	return r.s.ownAdvanced(section, leave, true)
}

// AdvancedOf returns cells and an opener for caller-collected advanced settings, or false if fewer than three exist or none are standard alongside them.
// The list uses key and "Advanced <of> settings", refreshing advanced on each draw.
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

// sectionList returns the list for a section: standard settings, child sections, and advanced settings either behind a row or inline.
// Typing searches the section and all nested sections.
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

// apart reports whether a section's advanced settings should collapse behind a row.
func (s *settings) apart(key string) bool { return apart(s.own(key)) }

// apart reports whether advanced settings should collapse behind a row (three or more alongside at least one standard setting).
func apart(everyday, rare []row) bool { return len(rare) >= 3 && len(everyday) > 0 }

// enter pushes a section view onto the hub.
func (s *settings) enter(section *configv1.Section) tea.Cmd {
	return s.hub.Push(s.sectionList(section))
}

// advanced opens the advanced settings view for section on the hub.
func (s *settings) advanced(section *configv1.Section) tea.Cmd {
	// Typing searches section and all nested sections.
	return s.behind(section, "", func(searching bool) []row {
		if searching {
			return s.found(section.GetKey())
		}
		_, rare := s.own(section.GetKey())
		return rare
	})
}

// behind pushes an advanced settings list onto the hub, re-evaluating rows on each draw and search; tag differentiates views for the same section.
func (s *settings) behind(section *configv1.Section, tag string, rows func(searching bool) []row) tea.Cmd {
	about := "Advanced " + section.GetTitle() + " settings"
	return s.hub.Push(s.list("Advanced", "settings:"+section.GetKey()+tag+":advanced", about, rows))
}

// ownAdvanced returns cells and a searchable opener for the advanced settings within section, excluding leave keys (and covered keys unless covered is true).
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

// mine splits settings directly in section (excluding leave keys) into standard and advanced rows, including covered picker keys when covered is true.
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

// advancedCells returns display cells for an Advanced row: label, forward chevron, and setting count summary.
func (s *settings) advancedCells(rare []row) []string {
	t := s.kit.Env.Theme
	return []string{"Advanced", render.Dim(t.Glyphs.Forward, t), render.Dim(s.tally(rare), t)}
}

// place returns the target section key where setting is displayed (either its own section or a parent GetInto target).
func (s *settings) place(setting *configv1.Setting) string {
	if section := s.section(setting.GetSection()); section != nil && section.GetInto() != "" {
		return section.GetInto()
	}
	return setting.GetSection()
}

// own splits placed settings for key into standard and advanced rows.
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

// children returns editable subsection rows under parent in server order, omitting redirected, screen-owned, and empty subsections,
// and inlining single-setting leaf subsections directly.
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

// singleSetting reports whether a non-screened section has zero visible subsections and one visible setting.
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

// found returns every section and setting under base (or the entire tree when empty) with section breadcrumb trails.
// Screen-owned sections are omitted as rows while their settings remain searchable individually.
func (s *settings) found(base string) []row {
	if rows, gathered := s.founds[base]; gathered {
		return rows
	}
	// Cache trails per section walk so sibling rows reuse the same path.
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
	// Cache search slices across draws for this revision; callers must not mutate them in place.
	rows = slices.Clip(rows)
	if s.founds != nil {
		s.founds[base] = rows
	}
	return rows
}

// theirs reports whether section belongs to a parent area rendered by a custom screen.
func (s *settings) theirs(section *configv1.Section) bool {
	area := s.areaOf(section)
	return area != nil && area.GetKey() != section.GetKey() && s.mounted(area.GetKey())
}

// visible reports whether a setting gets its own editable row (excluding internal, custom, covered, and table-entry fields).
func (s *settings) visible(setting *configv1.Setting) bool {
	return !setting.GetInternal() && !setting.GetCustom() && s.covered[setting.GetKey()] == "" && setting.GetEntryOf() == ""
}

// fields splits declared fields for one table entry (or nested group path) into standard and advanced rows.
func (s *settings) fields(table, name string, group ...string) (everyday, rare []row) {
	parts := make([]string, 0, 2+len(group))
	parts = append(parts, table, config.Escape(name))
	for _, g := range group {
		parts = append(parts, config.Escape(g))
	}
	start := strings.Join(parts, ".") + "."
	for _, setting := range s.entryFields[start] {
		_, _, grouped := config.Cut(strings.TrimPrefix(setting.GetKey(), start))
		switch {
		// Covered picker fields share a row with their covering picker; grouped fields appear on their own group page.
		case setting.GetEntryOf() != table || setting.GetInternal() || setting.GetCustom() || s.covered[setting.GetKey()] != "":
		case grouped:
		case setting.GetAdvanced():
			rare = append(rare, row{setting: setting})
		default:
			everyday = append(everyday, row{setting: setting})
		}
	}
	return everyday, rare
}

// entryGroups returns field group names for a table entry (or subgroups under group) in declaration order.
func (s *settings) entryGroups(table, name string, group ...string) []string {
	parts := make([]string, 0, 2+len(group))
	parts = append(parts, table, config.Escape(name))
	for _, g := range group {
		parts = append(parts, config.Escape(g))
	}
	start := strings.Join(parts, ".") + "."
	var out []string
	for _, setting := range s.entryFields[start] {
		if setting.GetEntryOf() != table || setting.GetInternal() {
			continue
		}
		if head, _, grouped := config.Cut(strings.TrimPrefix(setting.GetKey(), start)); grouped && !slices.Contains(out, head) {
			out = append(out, head)
		}
	}
	return out
}

// allFields returns a row for every declared field in one table entry, including grouped fields.
func (s *settings) allFields(table, name string) []row {
	var out []row
	for _, setting := range s.entryFields[table+"."+config.Escape(name)+"."] {
		if setting.GetEntryOf() == table && !setting.GetInternal() && !setting.GetCustom() && s.covered[setting.GetKey()] == "" {
			out = append(out, row{setting: setting})
		}
	}
	return out
}

// holds reports whether section or any nested section contains an editable setting or custom screen page.
func (s *settings) holds(key string) bool {
	return s.totals[key] > 0 || s.mounted(key)
}

// count returns the total and modified setting counts across section and its nested sections from the last read.
func (s *settings) count(key string) (total, changed int) {
	return s.totals[key], s.changes[key]
}

// changed returns how many settings in section and its nested sections differ from their defaults.
func (s *settings) changed(key string) int {
	return s.changes[key]
}

// cells returns a section row's display cells: title, change indicator or chevron, and formatted value or summary.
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

// inside returns the setting count summary shown on a row that opens a section, or empty for custom pages without direct settings.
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

// tally counts total and modified settings among rows.
func (s *settings) tally(rows []row) string {
	changed := 0
	for _, r := range rows {
		if s.differs(r.setting) {
			changed++
		}
	}
	return counted(len(rows), changed)
}

// counted formats a setting count summary, appending the modified count when nonzero.
func counted(total, changed int) string {
	said := strs.Count(total, "setting")
	if changed > 0 {
		said += ", " + strconv.Itoa(changed) + " changed"
	}
	return said
}

// value formats a setting value and its first status tag for row display, showing empty for unset variables.
// Text lists render every item, and truncated values appear in the detail pane.
func (s *settings) value(setting *configv1.Setting) string {
	shown := s.shown(setting)
	// Record lists use the server's record-count text rather than expanding items.
	if items := list(setting.GetValue()); setting.GetKind() == configv1.Kind_KIND_LIST && !recorded(setting) && len(items) > 0 {
		for i := range items {
			items[i] = s.itemWords(setting, items[i])
		}
		shown = strings.Join(items, ", ")
	}
	if setting.GetVariable() != "" && setting.GetSource() != configv1.Source_SOURCE_ENVIRONMENT {
		shown = ""
	}
	// Append at most one dim tag without truncating the primary value.
	if tags := s.tags(setting); len(tags) > 0 {
		tag := render.Dim(tags[0], s.kit.Env.Theme)
		if shown != "" {
			tag = render.Dim(" · ", s.kit.Env.Theme) + tag
		}
		shown += tag
	}
	return shown
}

// tags returns status tags for a setting value in priority order: invalid, locked, env var, restart, changed, and followed source.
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

// shown formats the setting value using its picker formatter when present, otherwise the server text.
func (s *settings) shown(setting *configv1.Setting) string {
	// A picker words one value. A list's items are worded one by one
	if picker, ok := s.picker(setting); ok && picker.Shown != nil && setting.GetKind() != configv1.Kind_KIND_LIST {
		if said := picker.Shown(s.ask(setting)); said != "" {
			return said
		}
	}
	return setting.GetShown()
}

// locked explains why a setting cannot be edited here, including the server's lock reason verbatim.
func locked(setting *configv1.Setting) string {
	return setting.GetTitle() + " cannot be changed here. " + setting.GetLocked()
}

// applies reports when a change takes effect unless already covered by a tag.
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

// global reports whether a section's settings are stored once globally rather than per profile.
func (s *settings) global(key string) bool {
	for at := s.section(key); at != nil; at = s.section(at.GetParent()) {
		if at.GetGlobal() {
			return true
		}
	}
	return false
}

// paged reports whether a custom screen page within area covers key so search links to that page.
func (s *settings) paged(area, key string) bool {
	return slices.ContainsFunc(s.pages[area], func(page tui.Page) bool { return page.Shows(key) })
}

// rowed reports whether search indexes items within area as individual rows rather than a single screen page.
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
