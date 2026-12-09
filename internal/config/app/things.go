package app

import (
	"cmp"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// things reports whether table entries are things with several named fields, which the user changes on the entry page
func things(setting *configv1.Setting) bool {
	return slices.ContainsFunc(setting.GetEntry().GetFields(), func(field *configv1.Setting) bool { return field.GetKey() != "" })
}

// entryAdvanced returns the row that opens the advanced fields for one entry and the action that opens their list. It returns false when
// there are too few advanced fields to put behind a row
func (s *settings) entryAdvanced(table, name string) ([]string, func() tea.Cmd, bool) {
	own, rare := s.fields(table, name)
	if !apart(own, rare) {
		return nil, nil, false
	}
	return s.advancedCells(rare), func() tea.Cmd { return s.entryBehind(table, name) }, true
}

// entryBehind opens the advanced fields for one entry over the hub
func (s *settings) entryBehind(table, name string) tea.Cmd {
	said := s.thingName(table, name)
	about := "Advanced " + said + " settings"
	return s.hub.Push(s.list("Advanced", "setting:"+table+":"+name+":advanced", about, func(bool) []row {
		_, rare := s.fields(table, name)
		return rare
	}))
}

// thingName returns the table entry name that the user sees
func (s *settings) thingName(table, name string) string {
	setting := s.find(table)
	return s.entryName(setting, setting.GetEntry(), name, true)
}

// thingRow is one row on a thing page: one field, a group of fields that opens its own page, the Advanced row for rarely changed fields,
// the Rename row or the Remove row
type thingRow struct {
	setting          *configv1.Setting
	group            string
	advanced         bool
	rename, removing bool
}

// groupTitle returns the title for a group of entry fields, made from the group key because no setting gives the group a title
func groupTitle(group string) string {
	return strs.Capital(strings.ReplaceAll(strings.ReplaceAll(group, "_", " "), "-", " "))
}

// groupPage returns the page for a group of entry fields at the given group path, with each field as an option row with the control for
// its kind
func (s *settings) groupPage(table, name string, path []string) *cards.List {
	said := s.thingName(table, name) + " " + s.kit.Env.Theme.Glyphs.Forward + " " + groupTitle(path[len(path)-1])
	key := "setting:" + table + ":" + name + ":" + strings.Join(path, ".")
	return s.list(groupTitle(path[len(path)-1]), key, said+" settings", func(bool) []row {
		own, rare := s.fields(table, name, path...)
		return append(own, rare...)
	})
}

// thing returns the page for one entry in a things table: its fields as option rows with their kinds' controls, each group of fields as a
// row that opens their page, the rarely changed fields behind Advanced, then Rename and Remove. Moved receives the new name when the
// thing is renamed.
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

// renameThing renames a thing the way renameEntry renames an entry. The thing page closes, and moved receives the new name once it is saved
func (s *settings) renameThing(setting *configv1.Setting, name string, page *cards.List, moved func(to string)) tea.Cmd {
	// The table value is decoded once per stored text because each key press checks the typed name against it. The value is shared, so a
	// caller that changes it must change a copy
	var read parsed
	held := func() map[string]any {
		entries, _ := read.of(s.current(setting).GetValue()).(map[string]any)
		return entries
	}
	return s.renameEntry(setting, setting.GetEntry(), "", name, held, func() tea.Cmd { return s.hub.Close(page) }, moved)
}

// renameEntry renames a table entry, or a value in a group of values under the path inside a free-form table entry. The new name is picked
// from a things table's things or a table's known names, otherwise typed, and a table with case-insensitive names also accepts the same
// name with different case. The whole table, or the group, is written in one write with the entry under its new name: the service
// recognizes the rename and renames the entry in place, so it keeps its position, its comments, its contents, its secrets and its variable
// references. Closing runs with the write when given, and moved receives the new name once it is saved.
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
			return "There is " + article(what) + " " + what + " named " + named(have) + " already."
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
				return s.hub.Say(said+" was not renamed because every "+what+" is in the list already.", cards.NoteInfo)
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

// addThing adds a thing to a table as a job: its name, picked from the table's things, from its known names, or typed, then only the fields
// the thing needs: the typed fields in one form, each choice from its list, and each field with a picker from that picker. The thing is
// saved after the last step, and shown receives its name. Typing a name that is already in the table opens that thing's page. So does a
// thing with a field that no step can set, and the page opens ready to set that field.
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
		case field.GetKind() == configv1.Kind_KIND_LIST && len(field.GetOptions()) == 0:
			typed = append(typed, field)
		default:
			later = append(later, field)
		}
	}
	values := map[string]any{}
	finish := func(name string) tea.Cmd {
		// A dotted field key puts the value inside its group
		entry := map[string]any{}
		for key, value := range values {
			entry = putAt(entry, key, value)
		}
		// The settings file does not keep an empty entry, so a thing with no asked fields is saved with the field defaults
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
		// A field no step can ask is set on the thing's page, which opens once the thing is kept
		var titles []string
		for _, field := range later {
			titles = append(titles, field.GetTitle())
		}
		told = "Added " + said + ", which still needs " + strs.And(titles) + "."
		return tea.Batch(flow.End(), s.keepEntry(setting, name, entry, told, func() { shown(name) }), open(name))
	}
	// Each field with a picker is picked from that picker. Every answer goes into the entry under its field key, and an empty answer removes
	// that key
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
	// The name is the last step when the thing needs nothing else, so its button says the job's verb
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
			return s.hub.Say("Every "+what+" is in the list already.", cards.NoteInfo)
		}
		return flow.PickVerb("", choices, "", last, func(choice tui.Choice) tea.Cmd { return ask(choice.ID) })
	}
	name := nameField(schema, what, func(typed string) string {
		if have, taken := holding(schema, held(), strings.TrimSpace(typed)); taken {
			return "There is " + article(what) + " " + what + " named " + s.entryName(setting, schema, have, true) + " already."
		}
		return ""
	})
	return flow.Ask("", []cards.Field{name}, "Next", func(answers map[string]string) tea.Cmd { return ask(strings.TrimSpace(answers["name"])) })
}

// optionTitle returns a setting option's title, or its value when it has no title.
func optionTitle(setting *configv1.Setting, option *configv1.Option) string {
	if option.GetTitle() != "" {
		return option.GetTitle()
	}
	return title(setting, option.GetValue())
}

// thingSummary returns a thing's contents for its row: every field it sets, each by title with its full value in words. It is empty until
// its fields are read.
func (s *settings) thingSummary(table, name string) string {
	every := s.allFields(table, name)
	var parts []string
	for _, r := range every {
		if r.setting.GetSource() != configv1.Source_SOURCE_DEFAULT {
			parts = append(parts, r.setting.GetTitle()+": "+s.shown(r.setting))
		}
	}
	// A thing with every field at its default shows the field count, like a section row
	if len(parts) == 0 && len(every) > 0 {
		return s.tally(every)
	}
	return strings.Join(parts, " · ")
}

// cleared returns the value that resetting a setting writes: null, or the field default when the field is the last field in its entry,
// because the settings file does not keep an empty entry and the thing would disappear. A field inside a group counts as the last field
// when the entry has only that group and the group has only that field
func (s *settings) cleared(setting *configv1.Setting) string {
	table := s.find(setting.GetEntryOf())
	if table == nil {
		return "null"
	}
	// The field key joins the table key, the entry name and the field key path through its groups, and each part keeps the spelling from
	// the settings file. An entry name with listed fields has no dot
	rest, below := strings.CutPrefix(setting.GetKey(), table.GetKey()+".")
	name, field, ok := strings.Cut(rest, ".")
	if !below || !ok {
		return "null"
	}
	entries, _ := decode(s.current(table).GetValue()).(map[string]any)
	node := entries[name]
	for part := range strings.SplitSeq(field, ".") {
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
