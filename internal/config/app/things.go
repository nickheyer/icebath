package app

import (
	"cmp"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// things reports whether table entries are multi-field objects edited on a dedicated entry page.
func things(setting *configv1.Setting) bool {
	return slices.ContainsFunc(setting.GetEntry().GetFields(), func(field *configv1.Setting) bool { return field.GetKey() != "" })
}

// entryAdvanced returns the Advanced row cells and open callback for one entry, or false if too few fields are advanced.
func (s *settings) entryAdvanced(table, name string) ([]string, func() tea.Cmd, bool) {
	own, rare := s.fields(table, name)
	if !apart(own, rare) {
		return nil, nil, false
	}
	return s.advancedCells(rare), func() tea.Cmd { return s.entryBehind(table, name) }, true
}

// entryBehind opens the advanced fields page for a table entry.
func (s *settings) entryBehind(table, name string) tea.Cmd {
	said := s.thingName(table, name)
	about := "Advanced " + said + " settings"
	return s.hub.Push(s.list("Advanced", "setting:"+table+":"+name+":advanced", about, func(bool) []row {
		_, rare := s.fields(table, name)
		return rare
	}))
}

// thingName returns the display name for a table entry.
func (s *settings) thingName(table, name string) string {
	setting := s.find(table)
	return s.entryName(setting, setting.GetEntry(), name, true)
}

// thingRow represents one row on an entry page: a field, field group, Advanced row, Rename row, or Remove row.
type thingRow struct {
	setting          *configv1.Setting
	group            string
	advanced         bool
	rename, removing bool
}

// groupTitle derives a display title from an entry field group key.
func groupTitle(group string) string {
	return strs.Capital(strings.ReplaceAll(strings.ReplaceAll(group, "_", " "), "-", " "))
}

// groupPage builds the settings list page for a nested entry field group.
func (s *settings) groupPage(table, name string, path []string) *cards.List {
	said := s.thingName(table, name) + " " + s.kit.Env.Theme.Glyphs.Forward + " " + groupTitle(path[len(path)-1])
	key := "setting:" + table + ":" + name + ":" + strings.Join(path, ".")
	return s.list(groupTitle(path[len(path)-1]), key, said+" settings", func(bool) []row {
		own, rare := s.fields(table, name, path...)
		return append(own, rare...)
	})
}

// thing builds the detail page for one structured table entry (fields, field groups, Advanced, Rename, and Remove).
// moved is invoked with the new name if the entry is renamed.
func (s *settings) thing(setting *configv1.Setting, name string, moved func(to string)) *cards.List {
	t := s.kit.Env.Theme
	table := setting.GetKey()
	said := func() string { return s.thingName(table, name) }
	var shown []thingRow
	var list *cards.List
	list = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   said(),
		Glyph:   t.Glyphs.Settings,
		Key:     "setting:" + table + ":" + name,
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Intro:   func() []string { return []string{setting.GetDescription()} },
		Columns: Columns,
		Rows: func() [][]string {
			own, rare := s.fields(table, name)
			shown = shown[:0]
			for _, r := range own {
				shown = append(shown, thingRow{setting: r.setting})
			}
			if apart(own, rare) {
				shown = append(shown, thingRow{advanced: true})
			} else {
				for _, r := range rare {
					shown = append(shown, thingRow{setting: r.setting})
				}
			}
			for _, group := range s.entryGroups(table, name) {
				shown = append(shown, thingRow{group: group})
			}
			shown = append(shown, thingRow{rename: true}, thingRow{removing: true})
			cells := make([][]string, len(shown))
			for i, r := range shown {
				switch {
				case r.setting != nil:
					cells[i] = s.cells(row{setting: r.setting})
				case r.advanced:
					cells[i] = s.advancedCells(rare)
				case r.group != "":
					own, rare := s.fields(table, name, r.group)
					cells[i] = []string{groupTitle(r.group), render.Dim(t.Glyphs.Forward, t), render.Dim(s.tally(append(own, rare...)), t)}
				case r.rename:
					cells[i] = []string{"Rename", "", ""}
				default:
					cells[i] = []string{"Remove", "", ""}
				}
			}
			return cells
		},
		Words: func(i int) string {
			if r := shown[i]; r.setting != nil {
				return s.wordsOf(row{setting: r.setting})
			}
			return ""
		},
		Detail: func(i int) []string {
			switch r := shown[i]; {
			case r.setting != nil:
				return s.detail(row{setting: r.setting})
			case r.advanced:
				return []string{"Advanced " + said() + " settings"}
			case r.removing:
				return []string{"Remove " + said() + " from " + setting.GetTitle() + "."}
			}
			return nil
		},
		Facts: func(i int) []render.Fact { return s.facts(row{setting: shown[i].setting}) },
		Free:  map[string]bool{"hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown) {
				return nil
			}
			switch r := shown[i]; {
			case r.setting != nil:
				return s.hints([]row{{setting: r.setting}}, 0)
			case r.advanced, r.group != "":
				return []wm.Hint{{Action: "hub.use", Label: "open"}}
			case r.rename:
				return []wm.Hint{{Action: "hub.use", Label: "rename"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "remove"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				switch r := shown[i]; {
				case r.setting != nil:
					return s.change(r.setting)
				case r.advanced:
					return s.entryBehind(table, name)
				case r.group != "":
					return s.hub.Push(s.groupPage(table, name, []string{r.group}))
				case r.rename:
					return s.renameThing(setting, name, list, moved)
				}
				l.Confirm(cards.Question{Text: "Remove " + said() + "?", Verb: "Remove", Deletes: true}, func() tea.Cmd {
					return tea.Batch(s.hub.Close(list), s.write(setting, "", name, nil, nil, "Removed "+said()+"."))
				})
				return nil
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if r := shown[i]; r.setting != nil {
					return s.reset(l, r.setting)
				}
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return s.read(nil) },
		},
	})
	list.ToggleDetail()
	s.views.Add(list)
	return list
}

// renameThing renames a structured table entry, closing its page and invoking moved after saving.
func (s *settings) renameThing(setting *configv1.Setting, name string, page *cards.List, moved func(to string)) tea.Cmd {
	// Parse once per stored string because each keystroke validates against it; treat the decoded map as read-only.
	var read parsed
	held := func() map[string]any {
		entries, _ := read.of(s.current(setting).GetValue()).(map[string]any)
		return entries
	}
	return s.renameEntry(setting, setting.GetEntry(), "", name, held, func() tea.Cmd { return s.hub.Close(page) }, moved)
}

// renameEntry prompts for a new name and saves the table or group with the renamed entry in place to preserve YAML comments, ordering, secrets, and references.
func (s *settings) renameEntry(setting *configv1.Setting, schema *configv1.Entry, path, name string, held func() map[string]any,
	closing func() tea.Cmd, moved func(to string)) tea.Cmd {
	key := setting.GetKey()
	what := noun(setting)
	if path != "" {
		what, schema = "value", nil
	}
	named := func(entry string) string { return s.entryName(setting, schema, entry, path == "") }
	taken := func(to string) string {
		if have, there := holding(schema, held(), to); there && have != name {
			return strs.Capital(article(what)) + " " + what + " named " + named(have) + " already exists."
		}
		return ""
	}
	said := named(name)
	title := "Rename " + said
	move := func(to string) tea.Cmd {
		if to == "" || to == name {
			return nil
		}
		if why := taken(to); why != "" {
			return s.fail(why)
		}
		whole := cloned(held())
		whole[to] = whole[name]
		delete(whole, name)
		encoded, err := encode(whole)
		if err != nil {
			return s.fail(lang.Reason(err))
		}
		told := "Renamed " + said + " to " + named(to) + "."
		at := strings.TrimSuffix(key+"."+path, ".")
		cmds := []tea.Cmd{s.keep(setting, map[string]string{at: encoded}, nil, false, told, func() {
			if moved != nil {
				moved(to)
			}
		})}
		if closing != nil {
			cmds = append([]tea.Cmd{closing()}, cmds...)
		}
		return tea.Batch(cmds...)
	}
	if path == "" {
		if cmd, ok := s.pickName(setting, title, "Rename", move); ok {
			return cmd
		}
		if known := schema.GetNames(); len(known) > 0 {
			var choices []tui.Choice
			for _, option := range known {
				if _, there := held()[option.GetValue()]; !there {
					choices = append(choices, tui.Choice{ID: option.GetValue(), Title: optionTitle(setting, option), Detail: option.GetDescription()})
				}
			}
			if len(choices) == 0 {
				return s.hub.Say(said+" was not renamed because every "+what+" is already in the list.", cards.NoteInfo)
			}
			return s.kit.Pick(s.hub, title, "Rename", choices, "", func(choice tui.Choice) tea.Cmd { return move(choice.ID) })
		}
	}
	field := nameField(schema, what, func(typed string) string { return taken(strings.TrimSpace(typed)) })
	if schema.GetIgnoreCase() {
		field.Help = "Names are case-insensitive, but you can change the capitalization."
	}
	field.Value, field.Select = name, true
	return s.kit.Ask(s.hub, title, field, "Rename", func(typed string) tea.Cmd { return move(strings.TrimSpace(typed)) })
}

// addThing runs a multi-step creation flow for a new table entry (name + required fields), opening an existing entry if its name is already present.
func (s *settings) addThing(setting *configv1.Setting, title string, held func() map[string]any, shown func(name string), open func(name string) tea.Cmd) tea.Cmd {
	schema := setting.GetEntry()
	what := noun(setting)
	flow := s.kit.Flow(s.hub, title)
	var typed, picked, chosen, later []*configv1.Setting
	for _, field := range schema.GetFields() {
		_, picker := s.kit.Picker(field.GetPicks())
		switch {
		case field.GetKey() == "" || !field.GetNeed():
		case picker:
			chosen = append(chosen, field)
		case field.GetKind() == configv1.Kind_KIND_CHOICE:
			picked = append(picked, field)
		case field.GetKind() == configv1.Kind_KIND_TEXT, field.GetKind() == configv1.Kind_KIND_NUMBER, field.GetKind() == configv1.Kind_KIND_DURATION:
			typed = append(typed, field)
		case field.GetKind() == configv1.Kind_KIND_LIST && len(field.GetOptions()) == 0 && len(field.GetNames()) == 0:
			typed = append(typed, field)
		default:
			later = append(later, field)
		}
	}
	values := map[string]any{}
	finish := func(name string) tea.Cmd {
		// Store dotted field keys under nested group maps.
		entry := map[string]any{}
		for key, value := range values {
			entry = putAt(entry, key, value)
		}
		// Seed field defaults when no required fields were collected so the non-empty entry persists in YAML.
		if len(entry) == 0 {
			for _, field := range schema.GetFields() {
				if value := decode(field.GetDefaultValue()); field.GetKey() != "" && value != nil {
					entry = putAt(entry, field.GetKey(), value)
				}
			}
		}
		said := s.entryName(setting, schema, name, true)
		told := "Added " + said + "."
		if len(later) == 0 {
			return tea.Batch(flow.End(), s.keepEntry(setting, name, entry, told, func() { shown(name) }))
		}
		// Open the entry page when remaining required fields must be configured there.
		var titles []string
		for _, field := range later {
			titles = append(titles, field.GetTitle())
		}
		told = "Added " + said + ". Set " + strs.And(titles) + " on its page."
		return tea.Batch(flow.End(), s.keepEntry(setting, name, entry, told, func() { shown(name) }), open(name))
	}
	// Collect picker-backed required fields one step at a time (clearing empty values).
	var choosing func(name string, at int) tea.Cmd
	choosing = func(name string, at int) tea.Cmd {
		if at == len(chosen) {
			return finish(name)
		}
		field := chosen[at]
		picker, _ := s.kit.Picker(field.GetPicks())
		key := field.GetKey()
		current := map[string]string{key: ""}
		if picker.Beside != nil {
			for _, other := range picker.Beside(key) {
				current[other] = ""
			}
		}
		verb := ""
		if at == len(chosen)-1 {
			verb = "Add"
		}
		_, of := tui.PickOf(field.GetPicks())
		return picker.Open(s.kit, s.hub, tui.Ask{Title: field.GetTitle(), Key: key, Values: current, Profile: s.named, Of: of, Verb: verb,
			Done: func(answers map[string]string) tea.Cmd {
				for other, answer := range answers {
					if value := decode(answer); value != nil {
						values[other] = value
					} else {
						delete(values, other)
					}
				}
				return choosing(name, at+1)
			}})
	}
	var choose func(name string, at int) tea.Cmd
	choose = func(name string, at int) tea.Cmd {
		if at == len(picked) {
			return choosing(name, 0)
		}
		field := picked[at]
		var choices []tui.Choice
		for _, option := range field.GetOptions() {
			choices = append(choices, tui.Choice{ID: option.GetValue(), Title: optionTitle(field, option), Detail: option.GetDescription()})
		}
		verb := ""
		if at == len(picked)-1 && len(chosen) == 0 {
			verb = "Add"
		}
		return flow.PickVerb(field.GetDescription(), choices, text(field.GetDefaultValue()), verb, func(choice tui.Choice) tea.Cmd {
			values[field.GetKey()] = choice.ID
			return choose(name, at+1)
		})
	}
	ask := func(name string) tea.Cmd {
		if _, taken := held()[name]; taken {
			return open(name)
		}
		if len(typed) == 0 {
			return choose(name, 0)
		}
		fields := make([]cards.Field, len(typed))
		for i, field := range typed {
			fields[i] = entryField(field, field.GetKey(), nil)
			fields[i].Required = true
		}
		verb := "Add"
		if len(picked)+len(chosen) > 0 {
			verb = "Next"
		}
		return flow.Ask("", fields, verb, func(answers map[string]string) tea.Cmd {
			for _, field := range typed {
				if value := fieldValue(field, answers[field.GetKey()], nil); value != nil {
					values[field.GetKey()] = value
				}
			}
			return choose(name, 0)
		})
	}
	// Use "Add" on the final button when no further steps follow the name prompt.
	last := ""
	if len(typed)+len(picked)+len(chosen) == 0 {
		last = "Add"
	}
	if cmd, ok := s.pickName(setting, title, last, ask); ok {
		return cmd
	}
	if known := schema.GetNames(); len(known) > 0 {
		var choices []tui.Choice
		for _, option := range known {
			if _, taken := held()[option.GetValue()]; !taken {
				choices = append(choices, tui.Choice{ID: option.GetValue(), Title: optionTitle(setting, option), Detail: option.GetDescription()})
			}
		}
		if len(choices) == 0 {
			return s.hub.Say("Every "+what+" is already in the list.", cards.NoteInfo)
		}
		return flow.PickVerb("", choices, "", last, func(choice tui.Choice) tea.Cmd { return ask(choice.ID) })
	}
	name := nameField(schema, what, func(typed string) string {
		if have, taken := holding(schema, held(), strings.TrimSpace(typed)); taken {
			return strs.Capital(article(what)) + " " + what + " named " + s.entryName(setting, schema, have, true) + " already exists."
		}
		return ""
	})
	return flow.Ask("", []cards.Field{name}, "Next", func(answers map[string]string) tea.Cmd { return ask(strings.TrimSpace(answers["name"])) })
}

// optionTitle returns an option's title, falling back to title(setting, value).
func optionTitle(setting *configv1.Setting, option *configv1.Option) string {
	if option.GetTitle() != "" {
		return option.GetTitle()
	}
	return title(setting, option.GetValue())
}

// thingSummary formats non-default field values for an entry row, or the field count when all fields use defaults.
func (s *settings) thingSummary(table, name string) string {
	every := s.allFields(table, name)
	var parts []string
	for _, r := range every {
		if r.setting.GetSource() != configv1.Source_SOURCE_DEFAULT {
			parts = append(parts, r.setting.GetTitle()+": "+s.shown(r.setting))
		}
	}
	// Show the field count when every field is at its default, matching section rows.
	if len(parts) == 0 && len(every) > 0 {
		return s.tally(every)
	}
	return strings.Join(parts, " · ")
}

// cleared returns the YAML value used to reset an entry field ("null", or the field's default if removing it would empty and delete the entry).
func (s *settings) cleared(setting *configv1.Setting) string {
	table := s.find(setting.GetEntryOf())
	if table == nil {
		return "null"
	}
	// Extract the unescaped entry name and remaining field path after "<table_key>.".
	rest, below := strings.CutPrefix(setting.GetKey(), table.GetKey()+".")
	name, field, ok := config.Cut(rest)
	if !below || !ok {
		return "null"
	}
	entries, _ := decode(s.current(table).GetValue()).(map[string]any)
	node := entries[name]
	for _, part := range config.Parts(field) {
		held, ok := node.(map[string]any)
		if !ok || len(held) != 1 {
			return "null"
		}
		for key, value := range held {
			if !strings.EqualFold(key, part) {
				return "null"
			}
			node = value
		}
	}
	return cmp.Or(setting.GetDefaultValue(), "null")
}
