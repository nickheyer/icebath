package app

import (
	"cmp"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	speechv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// nameHelp is the help line under the name field when the user adds or renames a program.
const nameHelp = "A name for the command: lower case letters, digits, - and _."

// nameCheck returns what is wrong with a typed program name before the form sends it, or an empty string when the name is valid.
func nameCheck(name string) string {
	if !config.Named(strings.ToLower(strings.TrimSpace(name))) {
		return "Use only lowercase letters, digits, - and _."
	}
	return ""
}

// commandHelp returns the help text that the table setting for the part declares for the command field in program entries.
func (p *page) commandHelp(k kind) string {
	for _, field := range p.options.Setting(k.table).GetEntry().GetFields() {
		if field.GetKey() == "command" {
			return field.GetHelp()
		}
	}
	return ""
}

// addProgram adds a user-defined program in two steps, first its name and then its command. The server receives the program only after the
// user sends the second step. The new program then becomes the chosen program, and the list cursor moves to its row.
func (p *page) addProgram(k kind, list *cards.List) tea.Cmd {
	f := p.kit.Flow(p.hub, "Add")
	return f.Ask("", []cards.Field{{ID: "name", Label: "Name", Help: nameHelp, Check: nameCheck}}, "Next", func(named map[string]string) tea.Cmd {
		name := strings.ToLower(strings.TrimSpace(named["name"]))
		field := cards.Field{ID: "command", Label: "Command", Help: p.commandHelp(k)}
		return f.Ask("", []cards.Field{field}, "Add", func(values map[string]string) tea.Cmd {
			p.hub.Busy("Adding the command " + name + "...")
			return tui.Call(p.hub, func() (*speechv1.ProgramReply, error) {
				ctx := p.kit.Env.Ctx
				reply, err := p.service.AddProgram(ctx, &speechv1.AddProgramRequest{Profile: p.profile, Kind: k.kind, Name: name,
					Command: strings.TrimSpace(values["command"])})
				if err == nil {
					// The setting stores the name as YAML text, so a name such as on or 123 stays a name and does not parse as a switch
					// or a number
					var chosen string
					if chosen, err = encode(reply.GetName()); err == nil {
						_, err = p.settings.Set(ctx, &configv1.SetRequest{Key: k.choice, Value: chosen, Profile: p.profile})
					}
				}
				return reply, err
			}, func(reply *speechv1.ProgramReply) tea.Cmd {
				return tea.Batch(f.End(), p.hub.Done("Added the command "+reply.GetName()+". It now "+k.does+"."),
					p.load(func() tea.Cmd { return p.inHand(list, reply.GetName()) }), p.follow(map[string]any{k.choice: reply.GetName()}))
			})
		})
	})
}

// inHand moves the list cursor to the service row with the given name.
func (p *page) inHand(list *cards.List, name string) tea.Cmd {
	list.Refresh()
	for _, k := range []kind{recognizers, voices} {
		if list.Key() != "voice:"+k.part {
			continue
		}
		for i, row := range p.partRows(k) {
			if row.service.GetName() == name {
				list.Select(i)
			}
		}
	}
	return nil
}

// removeProgram asks the user to confirm and then removes the user-defined program.
// A choice that selected the program returns to its default.
func (p *page) removeProgram(k kind, l *cards.List, name string) tea.Cmd {
	question := cards.Question{Text: "Remove the command " + name + "? Its settings go with it.", Verb: "Remove", Deletes: true}
	l.Confirm(question, func() tea.Cmd {
		p.hub.Busy("Removing the command " + name + "...")
		return tui.Call(p.hub, func() (*speechv1.ProgramReply, error) {
			return p.service.RemoveProgram(p.kit.Env.Ctx, &speechv1.RemoveProgramRequest{Profile: p.profile, Kind: k.kind, Name: name})
		}, func(reply *speechv1.ProgramReply) tea.Cmd {
			return tea.Batch(p.back(k), p.follow(map[string]any{k.choice: nil}), p.load(func() tea.Cmd {
				note := "Removed the command " + name + "."
				switch {
				case reply.GetChosen() && k.auto:
					note += " " + k.title + " uses the first service that is ready again."
				case reply.GetChosen():
					note += " " + p.voice.GetSpeaking().GetTitle() + " reads replies aloud again."
				}
				return p.hub.Done(note)
			}))
		})
	})
	return nil
}

// back returns to the part page from a page stacked above it.
func (p *page) back(k kind) tea.Cmd {
	for _, view := range p.views.Lists() {
		if view.Key() == "voice:"+k.part && p.hub.Holds(view) {
			return p.hub.PopTo(view)
		}
	}
	return nil
}

// programRow is one row on a program page: the use row, an entry field, a setting shared by every program, or the rename or remove row.
type programRow struct {
	use     bool
	field   *configv1.Setting
	setting *configv1.Setting
	rename  bool
	remove  bool
}

// programRows lists the current rows for a program page, or nil when the program is missing.
func (p *page) programRows(k kind, name string) []programRow {
	s := p.find(k, name)
	if s == nil {
		return nil
	}
	var rows []programRow
	if name != p.chosen(k) {
		rows = append(rows, programRow{use: true})
	}
	for _, field := range s.GetFields() {
		rows = append(rows, programRow{field: field})
	}
	if k.part == voices.part {
		for _, setting := range p.settingsOf(everyProgram...) {
			rows = append(rows, programRow{setting: setting})
		}
	}
	return append(rows, programRow{rename: true}, programRow{remove: true})
}

// programPage opens the page for a user-defined program. It lists the use row, each entry field with a control that fits its kind, the
// settings shared by every program when the program reads text aloud, then Rename and Remove.
func (p *page) programPage(k kind, name string) tea.Cmd {
	t := p.kit.Env.Theme
	var rows []programRow
	var view *cards.List
	view = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   name,
		Glyph:   t.Glyphs.Session,
		Key:     "voice:" + k.part + ":" + name,
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro:   func() []string { return p.serviceState(k, name) },
		Columns: configapp.Columns,
		Rows: func() [][]string {
			rows = p.programRows(k, name)
			cells := make([][]string, len(rows))
			for i, row := range rows {
				cells[i] = p.programCells(row)
			}
			return cells
		},
		Group: func(i int) string {
			if rows[i].setting != nil {
				return "Every command"
			}
			return ""
		},
		Detail: func(i int) []string {
			switch row := rows[i]; {
			case row.use:
				return []string{"Use " + name + " for " + strings.ToLower(k.title) + "."}
			case row.field != nil:
				return fieldDetail(row.field)
			case row.setting != nil:
				return p.options.Detail(row.setting)
			case row.rename:
				return []string{"Give the command another name."}
			}
			return []string{"Take the command out of icebath."}
		},
		Facts: func(i int) []render.Fact {
			if field := rows[i].field; field != nil {
				return []render.Fact{{Label: "Allowed", Value: field.GetBounds()}}
			}
			return p.options.Facts(rows[i].setting)
		},
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "There is no command "+name+".") },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(rows) {
				return nil
			}
			switch row := rows[i]; {
			case row.use:
				return []wm.Hint{{Action: "hub.use", Label: "use"}}
			case row.field != nil && row.field.GetKind() == configv1.Kind_KIND_TOGGLE:
				return []wm.Hint{{Action: "hub.use", Label: map[bool]string{true: "disable", false: "enable"}[row.field.GetValue() == "true"]}}
			case row.setting != nil:
				return p.options.Hints(row.setting)
			case row.rename:
				return []wm.Hint{{Action: "hub.use", Label: "rename"}}
			case row.remove:
				return []wm.Hint{{Action: "hub.use", Label: "remove"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "change"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				switch row := rows[i]; {
				case row.use:
					return p.write(name+" now "+k.does+".", map[string]any{k.choice: name})
				case row.field != nil:
					return p.changeField(k, name, row.field)
				case row.setting != nil:
					return p.options.Change(row.setting)
				case row.rename:
					return p.rename(k, name)
				}
				return p.removeProgram(k, l, name)
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				switch row := rows[i]; {
				case row.setting != nil:
					return p.options.Reset(l, row.setting)
				case row.field != nil && row.field.GetValue() != "" && !row.field.GetNeed():
					return p.saveField(k, name, row.field, "null")
				}
				return p.removeProgram(k, l, name)
			},
		},
	})
	view.ToggleDetail()
	p.watch(view)
	return p.hub.Push(view)
}

func (p *page) programCells(row programRow) []string {
	t := p.kit.Env.Theme
	switch {
	case row.use:
		return []string{"Use", "", ""}
	case row.field != nil:
		mark := ""
		if row.field.GetValue() != "" {
			mark = render.Cool("●", t)
		}
		return []string{row.field.GetTitle(), mark, row.field.GetShown()}
	case row.setting != nil:
		return p.options.Cells(row.setting)
	case row.rename:
		return []string{"Rename", "", ""}
	}
	return []string{"Remove", "", ""}
}

// fieldDetail returns the detail lines for a program field: its description, then its help when the field has help text.
func fieldDetail(field *configv1.Setting) []string {
	lines := []string{field.GetDescription()}
	if help := field.GetHelp(); help != "" {
		lines = append(lines, help)
	}
	return lines
}

// changeField changes a program field with the control that fits its kind: a toggle flips, a choice opens a picker, a list opens a name
// list, and any other kind opens a typed form.
func (p *page) changeField(k kind, name string, field *configv1.Setting) tea.Cmd {
	switch field.GetKind() {
	case configv1.Kind_KIND_TOGGLE:
		return p.saveField(k, name, field, map[bool]string{true: "false", false: "true"}[field.GetValue() == "true"])
	case configv1.Kind_KIND_CHOICE:
		var choices []tui.Choice
		for _, option := range field.GetOptions() {
			choices = append(choices, tui.Choice{ID: option.GetValue(), Title: option.GetTitle(), Detail: option.GetDescription()})
		}
		current := plain(field.GetValue())
		return p.kit.PickFrom(p.hub, field.GetTitle(), []string{field.GetDescription()}, "choose", choices, current, func(choice tui.Choice) tea.Cmd {
			value, _ := encode(choice.ID)
			if choice.ID == "" {
				value = "null"
			}
			return p.saveField(k, name, field, value)
		})
	case configv1.Kind_KIND_LIST:
		return p.namesList(k, name, field)
	}
	return p.typeField(k, name, field)
}

// typeField opens a form for typing a program field value. An empty value restores the default unless the program requires the field. The
// form shows a server refusal under the field.
func (p *page) typeField(k kind, name string, field *configv1.Setting) tea.Cmd {
	help := field.GetHelp()
	kind := cards.FieldText
	if field.GetKind() == configv1.Kind_KIND_NUMBER {
		kind = cards.FieldNumber
	}
	var form *cards.Form
	form = cards.NewForm(p.kit.Env, cards.FormSpec{
		Title:  field.GetTitle(),
		Fields: []cards.Field{{ID: "value", Label: field.GetTitle(), Help: help, Kind: kind, Value: plain(field.GetValue()), Select: true, Required: field.GetNeed()}},
		Submit: "Save",
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			text := strings.TrimSpace(values["value"])
			value := "null"
			if text != "" {
				value, _ = encode(typedValue(field, text))
			}
			return p.saveTyped(k, name, field, value, form)
		},
	})
	return p.hub.Push(form)
}

// typedValue decodes text from YAML for a number field. It returns the text unchanged for any other field, or when YAML decoding fails or
// gives a null value.
func typedValue(field *configv1.Setting, text string) any {
	if field.GetKind() == configv1.Kind_KIND_NUMBER {
		var number any
		if decoded, err := decodeYAML(text); err == nil {
			number = decoded
		}
		if number != nil {
			return number
		}
	}
	return text
}

// saveTyped saves a typed program field value through the server checks. The form closes when the server accepts the value, and otherwise
// shows the refusal under the field.
func (p *page) saveTyped(k kind, name string, field *configv1.Setting, value string, form *cards.Form) tea.Cmd {
	p.hub.Busy("Saving...")
	form.SetBusy(true)
	return tui.Async(func() func() tea.Cmd {
		_, err := p.service.ChangeProgram(p.kit.Env.Ctx, &speechv1.ChangeProgramRequest{Profile: p.profile, Kind: k.kind, Name: name,
			Field: field.GetKey(), Value: value})
		return func() tea.Cmd {
			form.SetBusy(false)
			if err != nil {
				p.hub.Quiet()
				form.SetError("value", lang.Reason(err))
				return nil
			}
			return tea.Batch(p.hub.Close(form), p.load(func() tea.Cmd { return p.fieldNote(k, name, field) }))
		}
	})
}

// saveField saves a program field value through the server checks.
func (p *page) saveField(k kind, name string, field *configv1.Setting, value string) tea.Cmd {
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*speechv1.ProgramReply, error) {
		return p.service.ChangeProgram(p.kit.Env.Ctx, &speechv1.ChangeProgramRequest{Profile: p.profile, Kind: k.kind, Name: name,
			Field: field.GetKey(), Value: value})
	}, func(*speechv1.ProgramReply) tea.Cmd {
		return p.load(func() tea.Cmd { return p.fieldNote(k, name, field) })
	})
}

// fieldNote shows the note after a program field save: the new value in words, or a plain saved note when the program no longer has
// that field.
func (p *page) fieldNote(k kind, name string, field *configv1.Setting) tea.Cmd {
	for _, now := range p.find(k, name).GetFields() {
		if now.GetKey() == field.GetKey() {
			return p.hub.Done(field.GetTitle() + " of " + name + " is now " + now.GetShown() + ".")
		}
	}
	return p.hub.Done("Saved " + field.GetTitle() + " of " + name + ".")
}

// namesList opens the names in a program list field. The user changes, removes or adds a name by typing it into a field labeled with the
// entry noun.
func (p *page) namesList(k kind, name string, field *configv1.Setting) tea.Cmd {
	t := p.kit.Env.Theme
	noun := cmp.Or(field.GetEntry().GetNoun(), "item")
	label := strs.Capital(noun)
	// seen is the field value at the last read, and items and rows come from that value. held rebuilds them only when the value changes.
	var seen string
	var items []string
	var rows [][]string
	read := false
	held := func() [][]string {
		now := ""
		for _, f := range p.find(k, name).GetFields() {
			if f.GetKey() == field.GetKey() {
				now = f.GetValue()
			}
		}
		if read && now == seen {
			return rows
		}
		read, seen, items, rows = true, now, nil, nil
		if now == "" {
			return rows
		}
		decoded, _ := decodeYAML(now)
		items = asList(decoded)
		rows = make([][]string, len(items))
		for i, item := range items {
			rows[i] = []string{item}
		}
		return rows
	}
	store := func(items []string, note string) tea.Cmd {
		value := "null"
		if len(items) > 0 {
			value, _ = encode(items)
		}
		p.hub.Busy("Saving...")
		return tui.Call(p.hub, func() (*speechv1.ProgramReply, error) {
			return p.service.ChangeProgram(p.kit.Env.Ctx, &speechv1.ChangeProgramRequest{Profile: p.profile, Kind: k.kind, Name: name,
				Field: field.GetKey(), Value: value})
		}, func(*speechv1.ProgramReply) tea.Cmd { return tea.Batch(p.hub.Done(note), p.load(nil)) })
	}
	ask := func(title, was, verb string, done func(item string) tea.Cmd) tea.Cmd {
		help := "An environment variable name."
		return p.kit.Ask(p.hub, title, cards.Field{Label: label, Value: was, Help: help, Select: was != ""}, verb, func(item string) tea.Cmd {
			return done(strings.ToUpper(item))
		})
	}
	list := cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   field.GetTitle(),
		Glyph:   t.Glyphs.Settings,
		Key:     "voice:" + k.part + ":" + name + ":" + field.GetKey(),
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro:   func() []string { return []string{field.GetDescription()} },
		Columns: []render.Column{{Flex: 1}},
		// held returns the same rows slice while the field value stays unchanged, so the list has nothing to compare
		Rows:  held,
		Empty: func() string { return "No " + noun + "s yet." },
		Free:  map[string]bool{"hub.add": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 {
				return []wm.Hint{{Action: "hub.add", Label: "add"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "change"}, {Action: "hub.add", Label: "add"}, {Action: "hub.remove", Label: "remove"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				was := items[i]
				return ask("Change a "+noun, was, "Save", func(item string) tea.Cmd {
					next := slices.Clone(items)
					next[i] = item
					return store(next, label+" "+was+" is now "+item+".")
				})
			},
			"hub.add": func(*cards.List, int) tea.Cmd {
				return ask("Add a "+noun, "", "Add", func(item string) tea.Cmd {
					if slices.Contains(items, item) {
						return p.hub.Done(item + " is on the list already.")
					}
					return store(append(slices.Clone(items), item), "Added "+item+".")
				})
			},
			"hub.remove": func(_ *cards.List, i int) tea.Cmd {
				gone := items[i]
				return store(slices.Delete(slices.Clone(items), i, i+1), "Removed "+gone+".")
			},
		},
	})
	p.views.Add(list)
	return p.hub.Push(list)
}

// rename gives a program another name, moves the choice to the new name when the choice selected the program, then shows the program page
// again under the new name.
func (p *page) rename(k kind, name string) tea.Cmd {
	var form *cards.Form
	form = cards.NewForm(p.kit.Env, cards.FormSpec{
		Title:  "Rename",
		Fields: []cards.Field{{ID: "value", Label: "Name", Help: nameHelp, Value: name, Select: true, Required: true, Check: nameCheck}},
		Submit: "Rename",
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			to := strings.ToLower(strings.TrimSpace(values["value"]))
			p.hub.Busy("Renaming...")
			form.SetBusy(true)
			return tui.Async(func() func() tea.Cmd {
				reply, err := p.service.ChangeProgram(p.kit.Env.Ctx, &speechv1.ChangeProgramRequest{Profile: p.profile, Kind: k.kind, Name: name, Rename: to})
				return func() tea.Cmd {
					form.SetBusy(false)
					if err != nil {
						p.hub.Quiet()
						form.SetError("value", lang.Reason(err))
						return nil
					}
					follow := tea.Cmd(nil)
					if reply.GetChosen() {
						follow = p.follow(map[string]any{k.choice: reply.GetName()})
					}
					return tea.Batch(p.back(k), p.hub.Done("The command "+name+" is now called "+reply.GetName()+"."), follow,
						p.load(func() tea.Cmd { return p.programPage(k, reply.GetName()) }))
				}
			})
		},
	})
	return p.hub.Push(form)
}

// plain returns the editable text for a YAML value in a form field. A string comes back unchanged, any other value comes back as trimmed
// YAML, and null or invalid YAML gives an empty string.
func plain(value string) string {
	decoded, err := decodeYAML(value)
	if err != nil || decoded == nil {
		return ""
	}
	switch v := decoded.(type) {
	case string:
		return v
	}
	return strings.TrimSpace(value)
}
