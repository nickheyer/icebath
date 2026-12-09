package app

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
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

// noun returns the word for one table entry: the noun that the setting declares, or "entry" when the setting has no noun
func noun(setting *configv1.Setting) string {
	if name := setting.GetEntry().GetNoun(); name != "" {
		return name
	}
	return "entry"
}

// entries lists a table setting's entries by name, to change, rename in place, add or remove on the hub, and path selects a group of values
// inside a free-form table entry. An entry is changed in the fields its setting declares. An entry in a table without declared fields is
// one value typed as text, or a group of values that opens in its own list. A thing opens its page, where it can be renamed.
func (s *settings) entries(setting *configv1.Setting, path string) *cards.List {
	t := s.kit.Env.Theme
	schema := setting.GetEntry()
	if path != "" {
		schema = nil
	}
	// The table value is decoded once per stored text and shared, so a caller that changes it must change a copy
	var read parsed
	held := func() map[string]any {
		whole := read.of(s.current(setting).GetValue())
		if path != "" {
			whole = config.Dig(whole, path)
		}
		entries, _ := whole.(map[string]any)
		return entries
	}
	what := noun(setting)
	if path != "" {
		what = "value"
	}
	heading := setting.GetTitle()
	if path != "" {
		heading = path[strings.LastIndex(path, ".")+1:]
	}
	said := func(name string) string { return s.entryName(setting, schema, name, path == "") }
	var names []string
	var view *cards.List
	// A thing with several named fields opens its own page, with one row per field
	thing := path == "" && things(setting)
	inHand := func(name string) { view.Select(slices.Index(names, name)) }
	open := func(name string, adding bool) tea.Cmd {
		if thing {
			return s.hub.Push(s.thing(setting, name, inHand))
		}
		value := held()[name]
		// A value group without declared fields opens in its own list
		if group, grouped := value.(map[string]any); grouped && len(schema.GetFields()) == 0 && group != nil && !strings.Contains(name, ".") {
			return s.hub.Push(s.entries(setting, strings.TrimPrefix(path+"."+name, ".")))
		}
		put := func(next any, from wm.Card, told string) tea.Cmd {
			return s.write(setting, path, name, next, from, told)
		}
		// An entry that is a list of records opens as that list
		if fields := schema.GetFields(); len(fields) == 1 && fields[0].GetKey() == "" && recorded(fields[0]) {
			return s.hub.Push(s.records(setting.GetKey()+":"+path+":"+name, said(name), fields[0].GetDescription(), fields[0].GetEntry(),
				func() []any {
					items, _ := held()[name].([]any)
					return items
				}, func(next []any, from wm.Card, told string) tea.Cmd { return put(next, from, told) }))
		}
		return s.hub.Push(s.entry(schema, said(name), value, adding, put))
	}
	adding := "Add " + article(what) + " " + what
	add := func() tea.Cmd {
		if thing {
			return s.addThing(setting, adding, held, inHand, func(name string) tea.Cmd { return open(name, false) })
		}
		// A table with entries named after things picks the name from those things. Names inside a group of values are free, and pickName
		// opens the picker whenever the setting has a picker, so only the top-level table calls it
		if path == "" {
			if cmd, ok := s.pickName(setting, adding, "", func(name string) tea.Cmd {
				_, taken := held()[name]
				return open(name, !taken)
			}); ok {
				return cmd
			}
		}
		// A table that knows the names its entries may have offers the ones it does not hold yet
		if known := schema.GetNames(); len(known) > 0 {
			var choices []tui.Choice
			for _, option := range known {
				if _, taken := held()[option.GetValue()]; !taken {
					choices = append(choices, tui.Choice{ID: option.GetValue(), Title: cmp.Or(option.GetTitle(), option.GetValue()), Detail: option.GetDescription()})
				}
			}
			if len(choices) == 0 {
				return s.hub.Say("Every "+what+" is in the list already.", cards.NoteInfo)
			}
			return s.kit.Pick(s.hub, adding, "choose", choices, "", func(choice tui.Choice) tea.Cmd { return open(choice.ID, true) })
		}
		return s.kit.Ask(s.hub, adding, nameField(schema, what, nil), "Next", func(name string) tea.Cmd {
			name = strings.TrimSpace(name)
			if have, taken := holding(schema, held(), name); taken {
				return open(have, false)
			}
			return open(name, true)
		})
	}
	view = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   heading,
		Glyph:   t.Glyphs.Settings,
		Key:     "setting:" + setting.GetKey() + ":" + path,
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Intro: func() []string {
			if path != "" {
				return nil
			}
			return opening(setting.GetDescription())
		},
		Columns: []render.Column{{}, {Flex: 1}},
		Rows: func() [][]string {
			entries := held()
			names = slices.Sorted(maps.Keys(entries))
			rows := make([][]string, len(names), len(names)+1)
			for i, name := range names {
				words := summary(schema, entries[name])
				if thing {
					words = cmp.Or(s.thingSummary(setting.GetKey(), name), words)
				}
				rows[i] = []string{said(name), render.Dim(words, t)}
			}
			return append(rows, []string{adding, render.Dim(t.Glyphs.Forward, t)})
		},
		Free: map[string]bool{"hub.add": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			switch {
			case i < 0:
				return []wm.Hint{{Action: "hub.add"}}
			case i >= len(names):
				return []wm.Hint{{Action: "hub.use", Label: "add"}}
			}
			// A thing opens its own page, where the user renames it. Any other entry is changed and renamed here
			if thing {
				return []wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "hub.add"}, {Action: "hub.remove"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "change"}, {Action: "hub.rename", Label: "rename"}, {Action: "hub.add"},
				{Action: "hub.remove"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i >= len(names) {
					return add()
				}
				return open(names[i], false)
			},
			"hub.add": func(*cards.List, int) tea.Cmd { return add() },
			"hub.rename": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(names) {
					return nil
				}
				if thing {
					return s.hub.Push(s.thing(setting, names[i], inHand))
				}
				return s.renameEntry(setting, schema, path, names[i], held, nil, inHand)
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if i >= len(names) {
					return nil
				}
				name := names[i]
				l.Confirm(cards.Question{Text: "Remove " + said(name) + "?", Verb: "Remove", Deletes: true},
					func() tea.Cmd { return s.write(setting, path, name, nil, nil, "Removed "+said(name)+".") })
				return nil
			},
		},
	})
	s.views.Add(view)
	return view
}

// groupList edits a declared group field in an entry's form.
// held reads the field's group, and put puts a changed group back for the form to save.
func (s *settings) groupList(field *configv1.Setting, held func() map[string]any, put func(next map[string]any) tea.Cmd) *cards.List {
	t := s.kit.Env.Theme
	schema := field.GetEntry()
	what := noun(field)
	said := func(name string) string { return s.entryName(field, schema, name, false) }
	var names []string
	var view *cards.List
	keep := func(next map[string]any, inHand string) tea.Cmd {
		cmd := put(next)
		view.Refresh()
		view.Select(slices.Index(names, inHand))
		return cmd
	}
	open := func(name string, adding bool) tea.Cmd {
		return s.hub.Push(s.entry(schema, said(name), held()[name], adding, func(next any, from wm.Card, _ string) tea.Cmd {
			group := cloned(held())
			group[name] = next
			return tea.Batch(s.hub.Close(from), keep(group, name))
		}))
	}
	adding := "Add " + article(what) + " " + what
	add := func() tea.Cmd {
		return s.kit.Ask(s.hub, adding, nameField(schema, what, nil), "Next", func(name string) tea.Cmd {
			name = strings.TrimSpace(name)
			if have, taken := holding(schema, held(), name); taken {
				return open(have, false)
			}
			return open(name, true)
		})
	}
	rename := func(name string) tea.Cmd {
		return s.kit.Ask(s.hub, "Rename "+said(name), nameField(schema, what, func(typed string) string {
			if have, there := holding(schema, held(), strings.TrimSpace(typed)); there && have != name {
				return "There is " + article(what) + " " + what + " named " + said(have) + " already."
			}
			return ""
		}), "Rename", func(to string) tea.Cmd {
			to = strings.TrimSpace(to)
			if to == "" || to == name {
				return nil
			}
			group := cloned(held())
			group[to] = group[name]
			delete(group, name)
			return keep(group, to)
		})
	}
	view = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   field.GetTitle(),
		Glyph:   t.Glyphs.Settings,
		Key:     "group:" + field.GetKey(),
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Intro:   func() []string { return opening(field.GetDescription()) },
		Columns: []render.Column{{}, {Flex: 1}},
		Rows: func() [][]string {
			entries := held()
			names = slices.Sorted(maps.Keys(entries))
			rows := make([][]string, len(names), len(names)+1)
			for i, name := range names {
				rows[i] = []string{said(name), render.Dim(summary(schema, entries[name]), t)}
			}
			return append(rows, []string{adding, render.Dim(t.Glyphs.Forward, t)})
		},
		Free: map[string]bool{"hub.add": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			switch {
			case i < 0:
				return []wm.Hint{{Action: "hub.add"}}
			case i >= len(names):
				return []wm.Hint{{Action: "hub.use", Label: "add"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "change"}, {Action: "hub.rename", Label: "rename"}, {Action: "hub.add"},
				{Action: "hub.remove"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i >= len(names) {
					return add()
				}
				return open(names[i], false)
			},
			"hub.add": func(*cards.List, int) tea.Cmd { return add() },
			"hub.rename": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(names) {
					return nil
				}
				return rename(names[i])
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(names) {
					return nil
				}
				name := names[i]
				l.Confirm(cards.Question{Text: "Remove " + said(name) + "?", Verb: "Remove", Deletes: true}, func() tea.Cmd {
					group := cloned(held())
					delete(group, name)
					return keep(group, "")
				})
				return nil
			},
		},
	})
	return view
}

// groupWords returns a group field's count of entries, in a few words.
func groupWords(field *configv1.Setting, value string) string {
	group, _ := entryValue(value).(map[string]any)
	if len(group) == 0 {
		return ""
	}
	return strs.Count(len(group), noun(field))
}

// nameField returns the form field that asks for a new table entry name, with the label that the table declares for names. It refuses a
// name that cannot be one part of a key, then calls check, which refuses a name that the table has already
func nameField(schema *configv1.Entry, what string, check func(typed string) string) cards.Field {
	return cards.Field{ID: "name", Label: cmp.Or(schema.GetName(), strs.Capital(what)+" name"), Required: true,
		Check: func(typed string) string {
			if err := config.KeyName(typed); err != nil {
				return err.Error()
			}
			if check == nil {
				return ""
			}
			return check(typed)
		}}
}

// holding returns the table key for a typed name: the same name, or, when the table ignores case in names, the first key in sorted order
// that differs from the name only in case. It returns false when the table has no matching key
func holding(schema *configv1.Entry, held map[string]any, name string) (string, bool) {
	if _, ok := held[name]; ok {
		return name, true
	}
	if schema.GetIgnoreCase() {
		for _, have := range slices.Sorted(maps.Keys(held)) {
			if strings.EqualFold(have, name) {
				return have, true
			}
		}
	}
	return "", false
}

// write saves one table entry under its own key, and nil removes it, so a pinned part of the table is refused on its own and the rest of
// the table is never copied over. An entry with a dot in its name, which a key can't express, is written with the whole table.
func (s *settings) write(setting *configv1.Setting, path, name string, value any, from wm.Card, told string) tea.Cmd {
	key := setting.GetKey() + "." + strings.TrimPrefix(path+"."+name, ".")
	if strings.Contains(name, ".") {
		whole, _ := decode(s.current(setting).GetValue()).(map[string]any)
		whole = cloned(whole)
		group := whole
		if path != "" {
			for _, part := range strings.Split(path, ".") {
				next, _ := group[part].(map[string]any)
				next = cloned(next)
				group[part], group = next, next
			}
		}
		if value == nil {
			delete(group, name)
		} else {
			group[name] = value
		}
		key, value = setting.GetKey(), whole
	}
	encoded := "null"
	if value != nil {
		var err error
		if encoded, err = encode(value); err != nil {
			return s.fail(lang.Reason(err))
		}
	}
	return s.save(setting, key, encoded, from, told)
}

// cloned returns a copy of group that the caller may change, or an empty map when group is nil
func cloned(group map[string]any) map[string]any {
	if group == nil {
		return map[string]any{}
	}
	return maps.Clone(group)
}

// entry returns the form for one table entry or list record, titled with said: the fields its setting declares, or one field for an
// entry that is a single value. An empty field is left out of the entry, so its default applies. An empty secret keeps its current value.
// A saved entry's field that the user did not change keeps the entry's value. Put writes the form's values.
func (s *settings) entry(schema *configv1.Entry, said string, value any, adding bool, put func(value any, from wm.Card, told string) tea.Cmd) *cards.Form {
	submit, told := "Save", "Saved "+said+"."
	if adding {
		submit, told = "Add", "Added "+said+"."
	}
	declared := schema.GetFields()
	single := len(declared) == 1 && declared[0].GetKey() == ""
	group, _ := value.(map[string]any)
	var fields []cards.Field
	switch {
	case single:
		fields = []cards.Field{entryField(declared[0], "value", value)}
		fields[0].Label = said
	case len(declared) > 0:
		for _, field := range declared {
			fields = append(fields, entryField(field, field.GetKey(), heldAt(group, field.GetKey())))
		}
	default:
		fields = []cards.Field{{ID: "value", Label: strs.Capital(cmp.Or(schema.GetNoun(), "entry")), Value: entryText(value)}}
	}
	var form *cards.Form
	form = cards.NewForm(s.kit.Env, cards.FormSpec{
		Title:  said,
		Fields: fields,
		Submit: submit,
		// A list that names things picks each item with their picker.
		Item: func(_ *cards.Form, field cards.Field) func(heading, was string, done func(item string) tea.Cmd) tea.Cmd {
			for _, declared := range declared {
				if cmp.Or(declared.GetKey(), "value") == field.ID {
					return s.itemAsker(declared)
				}
			}
			return nil
		},
		Pick: func(f *cards.Form, field cards.Field) tea.Cmd {
			for _, declared := range declared {
				if cmp.Or(declared.GetKey(), "value") != field.ID {
					continue
				}
				had := heldAt(group, declared.GetKey())
				if single {
					had = value
				}
				kind := declared.GetKind()
				switch {
				case !declared.GetSecret() && masks(declared, had):
					// A group of values that holds a secret kept is changed in the settings file, as no field here shows its secrets
					return s.hub.Say(declared.GetTitle()+" can't be changed here because it contains saved secrets. Edit it in Settings files.",
						cards.NoteInfo)
				case kind == configv1.Kind_KIND_TABLE && declared.GetEntry() != nil:
					// A declared group opens its entries' editor, and each change goes into the field.
					held := func() map[string]any {
						entries, _ := entryValue(f.Values()[field.ID]).(map[string]any)
						return entries
					}
					return s.hub.Push(s.groupList(declared, held, func(next map[string]any) tea.Cmd {
						text := ""
						if len(next) > 0 {
							data, _ := json.Marshal(next)
							text = string(data)
						}
						return f.Commit(field.ID, text)
					}))
				}
			}
			var choices []tui.Choice
			for _, choice := range field.Choices {
				choices = append(choices, tui.Choice{ID: choice.Value, Title: choice.Label, Detail: choice.Meaning})
			}
			return s.kit.Pick(s.hub, field.Label, "choose", choices, field.Value, func(choice tui.Choice) tea.Cmd {
				return f.Commit(field.ID, choice.ID)
			})
		},
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			// A saved entry field that the user left unchanged keeps the value from the listing, so the service sees no change and leaves
			// the field untouched in the settings file
			untouched := func(i int) bool { return !adding && values[fields[i].ID] == fields[i].Value }
			switch {
			case single && untouched(0):
				return put(value, form, told)
			case single:
				return put(fieldValue(declared[0], values["value"], value), form, told)
			case len(declared) == 0 && untouched(0):
				return put(value, form, told)
			case len(declared) == 0:
				return put(entryValue(values["value"]), form, told)
			}
			next := cloned(group)
			for i, field := range declared {
				if untouched(i) {
					continue
				}
				next = putAt(next, field.GetKey(), fieldValue(field, values[field.GetKey()], heldAt(group, field.GetKey())))
			}
			return put(next, form, told)
		},
	})
	return form
}

// titles returns the option titles for values in a list setting with named options, joined for a row or a field
func titles(field *configv1.Setting, values []string) string {
	said := make([]string, len(values))
	for i, value := range values {
		said[i] = title(field, value)
	}
	return strings.Join(said, ", ")
}

// fieldWords returns a short summary of the entry value for a declared field. A secret shows the hidden mark once it is set, like a
// secret setting row, and a secret that refers to a variable shows the reference. A list with named options shows the option titles
func fieldWords(field *configv1.Setting, value any) string {
	text, _ := value.(string)
	switch items, listed := value.([]any); {
	case field.GetSecret() && config.Reference(text):
		// A secret that refers to a variable shows the reference, which is safe to show
		return text
	case field.GetSecret() && kept(value):
		return config.Hidden
	case field.GetSecret():
		return ""
	case listed && len(field.GetOptions()) > 0 && len(items) > 0:
		values := make([]string, len(items))
		for i, item := range items {
			values[i] = fmt.Sprint(item)
		}
		return titles(field, values)
	}
	return entryWords(value)
}

// Whether a list setting or field holds records, each a group of declared fields, rather than text
func recorded(setting *configv1.Setting) bool {
	return setting.GetKind() == configv1.Kind_KIND_LIST && len(setting.GetEntry().GetFields()) > 0
}

// kept reports whether a secret has a value, which the service sends as the mask
func kept(value any) bool {
	text, isText := value.(string)
	return value != nil && (!isText || text != "")
}

// masks reports whether a value contains a saved secret, which the service sends as the mask, where the setting declares a secret: the
// value itself for a secret setting, otherwise any table entry or list record with a secret field, at any depth
func masks(setting *configv1.Setting, value any) bool {
	if setting.GetSecret() {
		return value == config.Hidden
	}
	fields := setting.GetEntry().GetFields()
	if len(fields) == 0 {
		return false
	}
	switch held := value.(type) {
	case map[string]any:
		if setting.GetKind() != configv1.Kind_KIND_TABLE {
			return false
		}
		for _, entry := range held {
			if entryMasks(fields, entry) {
				return true
			}
		}
	case []any:
		if setting.GetKind() == configv1.Kind_KIND_LIST {
			return slices.ContainsFunc(held, func(record any) bool { return entryMasks(fields, record) })
		}
	}
	return false
}

// entryMasks reports whether one table entry or list record contains a saved secret in a field that the schema marks secret. A
// single-value entry is checked as one value, and other entries are checked field by field, including fields inside groups, with keys
// matched in any case like heldAt
func entryMasks(fields []*configv1.Setting, entry any) bool {
	if len(fields) == 1 && fields[0].GetKey() == "" {
		return masks(fields[0], entry)
	}
	group, _ := entry.(map[string]any)
	for _, field := range fields {
		if field.GetKey() != "" && masks(field, heldAt(group, field.GetKey())) {
			return true
		}
	}
	return false
}

// heldAt returns the entry value for a declared field key. A dotted key reaches into a group, with the group name first and the rest of
// the key after it. Each name matches in any case, like a declared key. It returns nil when the entry has no value for the key
func heldAt(entry map[string]any, key string) any {
	var node any = entry
	for part := range strings.SplitSeq(key, ".") {
		group, _ := node.(map[string]any)
		node = nil
		if value, ok := group[part]; ok {
			node = value
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(group)) {
			if strings.EqualFold(name, part) {
				node = group[name]
				break
			}
		}
	}
	return node
}

// putAt returns a copy of entry with value set under the declared field key, and a nil value removes the key. A dotted key reaches into a
// group, which putAt copies before the change, and putAt removes a group that the change leaves empty
func putAt(entry map[string]any, key string, value any) map[string]any {
	out := cloned(entry)
	head, rest, grouped := strings.Cut(key, ".")
	if !grouped {
		if value == nil {
			delete(out, key)
		} else {
			out[key] = value
		}
		return out
	}
	group, _ := out[head].(map[string]any)
	if group = putAt(group, rest, value); len(group) == 0 {
		delete(out, head)
	} else {
		out[head] = group
	}
	return out
}

// heldWords counts the values in a group field or the records in a list field and returns the count in a few words
func heldWords(field *configv1.Setting, value any) string {
	noun := field.GetEntry().GetNoun()
	switch held := value.(type) {
	case []any:
		return strs.Count(len(held), cmp.Or(noun, "entry"))
	case map[string]any:
		return strs.Count(len(held), cmp.Or(noun, "value"))
	}
	return entryWords(value)
}

// records shows a list's records, each a group of the fields the list declares, to change, add or remove on the hub. Key identifies the
// view, heading and about describe the list, held reads the current records and put writes them all.
func (s *settings) records(key, heading, about string, schema *configv1.Entry, held func() []any, put func(next []any, from wm.Card, told string) tea.Cmd) *cards.List {
	t := s.kit.Env.Theme
	what := cmp.Or(schema.GetNoun(), "entry")
	// named labels a record in a note or a question with the text in its first field, unless that field is secret or empty, and otherwise
	// with the noun and the record position
	named := func(i int, record any) string {
		if group, ok := record.(map[string]any); ok && len(schema.GetFields()) > 0 && !schema.GetFields()[0].GetSecret() {
			if text, ok := heldAt(group, schema.GetFields()[0].GetKey()).(string); ok && strings.TrimSpace(text) != "" {
				return text
			}
		}
		return what + " " + strconv.Itoa(i+1)
	}
	open := func(i int) tea.Cmd {
		records := held()
		adding := i >= len(records)
		var record any
		said := "Add " + article(what) + " " + what
		if !adding {
			record, said = records[i], named(i, records[i])
		}
		return s.hub.Push(s.entry(schema, said, record, adding, func(value any, from wm.Card, _ string) tea.Cmd {
			next := slices.Clone(held())
			told := "Saved " + named(i, value) + "."
			if i >= len(next) {
				next, told = append(next, value), "Added "+named(i, value)+"."
			} else {
				next[i] = value
			}
			return put(next, from, told)
		}))
	}
	view := cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   heading,
		Glyph:   t.Glyphs.Settings,
		Key:     "setting:" + key,
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro:   func() []string { return opening(about) },
		Columns: []render.Column{{Right: true}, {Flex: 1}},
		Rows: func() [][]string {
			records := held()
			rows := make([][]string, len(records), len(records)+1)
			for i, record := range records {
				rows[i] = []string{render.Dim(strconv.Itoa(i+1), t), summary(schema, record)}
			}
			return append(rows, []string{"", s.adder("Add " + article(what) + " " + what)})
		},
		Facts: func(i int) []render.Fact {
			records := held()
			if i < 0 || i >= len(records) {
				return nil
			}
			group, _ := records[i].(map[string]any)
			var facts []render.Fact
			for _, field := range schema.GetFields() {
				if value := heldAt(group, field.GetKey()); value != nil {
					facts = append(facts, render.Fact{Label: field.GetTitle(), Value: fieldWords(field, value)})
				}
			}
			return facts
		},
		Free: map[string]bool{"hub.add": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			switch {
			case i < 0:
				return []wm.Hint{{Action: "hub.add"}}
			case i >= len(held()):
				return []wm.Hint{{Action: "hub.use", Label: "add"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "change"}, {Action: "hub.add"}, {Action: "hub.remove"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd { return open(min(i, len(held()))) },
			"hub.add": func(*cards.List, int) tea.Cmd { return open(len(held())) },
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if i >= len(held()) {
					return nil
				}
				name := named(i, held()[i])
				l.Confirm(cards.Question{Text: "Remove " + name + "?", Verb: "Remove", Deletes: true}, func() tea.Cmd {
					next := slices.Delete(slices.Clone(held()), i, i+1)
					return put(next, nil, "Removed "+name+".")
				})
				return nil
			},
		},
	})
	view.ToggleDetail()
	s.views.Add(view)
	return view
}

// entryField returns the form field for one declared entry field. It opens with the entry value for that field and shows the field
// description and help below it and the unit after it. A field left empty is left out of the entry
func entryField(field *configv1.Setting, id string, value any) cards.Field {
	// A field the entry leaves out opens with its default, selected, unless it follows another setting or is left empty by default
	fromDefault := false
	if value == nil && !field.GetSecret() {
		value, fromDefault = defaultOf(field), true
	}
	_, tag := inputOf(field, value)
	out := cards.Field{ID: id, Label: field.GetTitle(), Help: strings.TrimSpace(field.GetDescription() + "\n" + field.GetHelp()), Select: fromDefault,
		Unit: tag, Required: field.GetNeed(), Check: func(typed string) string {
			if strings.TrimSpace(typed) == "" {
				return ""
			}
			return check(field, typed, tag)
		}}
	switch {
	case field.GetSecret():
		out.Kind = cards.FieldSecret
		// A secret kept is never shown, and the field left empty keeps it
		if kept(value) {
			out.Required = false
		}
	case masks(field, value):
		// A group of values with a saved secret is never shown as editable text. The field shows a summary of its contents and stays unchanged
		out.Kind, out.Picked, out.Value = cards.FieldChoice, true, entryText(value)
		out.Says = func(string) string { return heldWords(field, value) }
	case field.GetKind() == configv1.Kind_KIND_TOGGLE:
		out.Kind = cards.FieldBool
		on, _ := value.(bool)
		out.Value = strconv.FormatBool(on)
	case field.GetKind() == configv1.Kind_KIND_CHOICE:
		// An emptied choice is left out of the entry, the same as an empty field
		out.Kind, out.Unset = cards.FieldChoice, !field.GetNeed()
		out.Value, _ = value.(string)
		for _, option := range field.GetOptions() {
			out.Choices = append(out.Choices, cards.Choice{Value: option.GetValue(), Label: title(field, option.GetValue()), Meaning: option.GetDescription()})
		}
	case field.GetKind() == configv1.Kind_KIND_LIST:
		// The form's list editor changes it. Named values are ticked, and other items typed or picked.
		out.Kind, out.Value, out.Ordered = cards.FieldList, fieldInput(field, value), field.GetOrdered()
		out.Adding, out.Choices = adds(field.GetEntry().GetNoun(), field.GetTitle()), optionChoices(field)
	case field.GetKind() == configv1.Kind_KIND_NUMBER, field.GetKind() == configv1.Kind_KIND_DURATION:
		// A number opens as a setting's field does.
		// A share opens in percent, a size in its unit, and a length as 90s or 1h.
		out.Value, _ = inputOf(field, value)
	case field.GetKind() == configv1.Kind_KIND_TABLE:
		out.Value = entryText(value)
		if len(field.GetEntry().GetFields()) > 0 || field.GetEntry() != nil {
			out.Kind, out.Picked, out.Unset = cards.FieldChoice, true, !field.GetNeed()
			out.Says = func(value string) string { return groupWords(field, value) }
		}
	default:
		out.Value = entryText(value)
	}
	return out
}

// fieldInput returns the text an entry's field opens with in entryField.
func fieldInput(field *configv1.Setting, value any) string {
	switch field.GetKind() {
	case configv1.Kind_KIND_NUMBER, configv1.Kind_KIND_DURATION:
		text, _ := inputOf(field, value)
		return text
	case configv1.Kind_KIND_LIST:
		items, _ := value.([]any)
		parts := make([]string, len(items))
		for i, item := range items {
			parts[i] = fmt.Sprint(item)
		}
		return cards.ItemsValue(parts)
	}
	return entryText(value)
}

// defaultOf returns the default an entry's field opens with.
// A follower, a secret and a field empty by default get nil.
func defaultOf(field *configv1.Setting) any {
	if field.GetFrom() != "" || field.GetSecret() {
		return nil
	}
	value := decode(field.GetDefaultValue())
	unset := field.GetEmpty() || field.GetNullable()
	switch v := value.(type) {
	case string:
		if v == "" {
			return nil
		}
	case int:
		if v == 0 && unset {
			return nil
		}
	case float64:
		if v == 0 && unset {
			return nil
		}
	case []any:
		if len(v) == 0 {
			return nil
		}
	case map[string]any:
		if len(v) == 0 {
			return nil
		}
	}
	return value
}

// fieldValue returns the value an entry saves for a declared field from its form field's text. An empty field gives nil, and the entry then
// leaves the field out. An empty secret keeps its previous value, which the service sends masked once it is set, and so does a group of
// values that contains such a secret.
func fieldValue(field *configv1.Setting, typed string, had any) any {
	typed = strings.TrimSpace(typed)
	// A field the entry left out and saved as it opened, with its default, stays out
	opened := had
	if def := defaultOf(field); had == nil && def != nil {
		if typed == fieldInput(field, def) {
			return nil
		}
		opened = def
	}
	switch {
	case field.GetKind() == configv1.Kind_KIND_TOGGLE:
		// A switch left at its default is left out of the entry, like any other unchanged field
		if on, _ := decode(field.GetDefaultValue()).(bool); on == (typed == "true") {
			return nil
		}
		return typed == "true"
	case typed == "" && field.GetSecret():
		return had
	case !field.GetSecret() && masks(field, had) && typed == entryText(had):
		// A group of values with a saved secret goes back unchanged, and the service matches each masked secret to the value it stores
		return had
	case typed == "":
		return nil
	}
	switch field.GetKind() {
	case configv1.Kind_KIND_NUMBER, configv1.Kind_KIND_DURATION:
		// The field's tag comes from the value it opened with.
		_, tag := inputOf(field, opened)
		if number, err := typedOf(field, typed, tag); err == nil {
			return number
		}
	case configv1.Kind_KIND_LIST:
		var items []any
		for _, item := range cards.ItemsOf(typed) {
			items = append(items, item)
		}
		return items
	case configv1.Kind_KIND_TABLE:
		return entryValue(typed)
	}
	return typed
}

// summary returns an entry's contents for its row: its whole value, or every field it sets, with declared fields shown by title.
func summary(schema *configv1.Entry, value any) string {
	// An entry that is a list of records shows the record count
	if fields := schema.GetFields(); len(fields) == 1 && fields[0].GetKey() == "" && recorded(fields[0]) {
		records, _ := value.([]any)
		if len(records) == 0 {
			return ""
		}
		return strs.Count(len(records), cmp.Or(fields[0].GetEntry().GetNoun(), "entry"))
	}
	group, grouped := value.(map[string]any)
	if !grouped {
		return entryWords(value)
	}
	var parts []string
	named := map[string]bool{}
	for _, field := range schema.GetFields() {
		held := heldAt(group, field.GetKey())
		named[strings.SplitN(field.GetKey(), ".", 2)[0]] = true
		if held != nil {
			parts = append(parts, field.GetTitle()+": "+fieldWords(field, held))
		}
	}
	for _, key := range slices.Sorted(maps.Keys(group)) {
		if !named[key] {
			parts = append(parts, key+": "+entryWords(group[key]))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " · ")
}

// entryText returns the text that edits a table entry: an empty string for nil, a string unchanged, and any other value as the JSON text
// that the field reads back
func entryText(value any) string {
	if value == nil {
		return ""
	}
	if text, ok := value.(string); ok {
		return text
	}
	data, _ := json.Marshal(value)
	return string(data)
}

// Value of an entry from the text of its field: JSON taken as JSON, anything else as text
func entryValue(text string) any {
	var value any
	if json.Unmarshal([]byte(text), &value) == nil {
		return value
	}
	return strings.TrimSpace(text)
}

// Value of an entry as a few words
func entryWords(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case bool:
		if v {
			return "On"
		}
		return "Off"
	case string:
		return v
	case []any:
		if len(v) == 0 {
			return ""
		}
		parts := make([]string, len(v))
		for i, item := range v {
			parts[i] = entryText(item)
		}
		return strings.Join(parts, ", ")
	case map[string]any:
		return strs.Count(len(v), "value")
	}
	return entryText(value)
}

// single reports whether table entries are single values typed as text, such as headers or variables: one declared field without a key
func single(setting *configv1.Setting) bool {
	fields := setting.GetEntry().GetFields()
	if len(fields) != 1 || fields[0].GetKey() != "" {
		return false
	}
	switch fields[0].GetKind() {
	case configv1.Kind_KIND_TEXT, configv1.Kind_KIND_NUMBER, configv1.Kind_KIND_DURATION:
		return true
	}
	return fields[0].GetSecret()
}

// pairs lists a table of single values, such as headers or variables: a row per name with its full value, enter to change the value,
// rename to rename it in place, alt+n to ask for the name and then the value as one job, and ctrl+d to remove a pair after a confirmation.
func (s *settings) pairs(setting *configv1.Setting) *cards.List {
	t := s.kit.Env.Theme
	schema := setting.GetEntry()
	field := schema.GetFields()[0]
	what := noun(setting)
	// The table value is decoded once per stored text and shared, so a caller that changes it must change a copy
	var read parsed
	held := func() map[string]any {
		entries, _ := read.of(s.current(setting).GetValue()).(map[string]any)
		return entries
	}
	said := func(name string) string { return s.entryName(setting, schema, name, true) }
	var names []string
	var view *cards.List
	put := func(name string) func(value any, from wm.Card, told string) tea.Cmd {
		return func(value any, from wm.Card, told string) tea.Cmd {
			return s.write(setting, "", name, value, from, told)
		}
	}
	add := func() tea.Cmd {
		flow := s.kit.Flow(s.hub, "Add "+article(what)+" "+what)
		value := func(name string) tea.Cmd {
			asked := entryField(field, "value", nil)
			// The value of a named entry is asked under that name, never as a value alone
			asked.Label, asked.Required = said(name), true
			return flow.Ask("", []cards.Field{asked}, "Add", func(values map[string]string) tea.Cmd {
				kept := fieldValue(field, values["value"], nil)
				// The list selects the new entry once it is saved
				return tea.Batch(flow.End(), s.keepEntry(setting, name, kept, "Added "+said(name)+".", func() { view.Select(slices.Index(names, name)) }))
			})
		}
		// A table with entries named after things picks the name from those things
		if cmd, ok := s.pickName(setting, "Add "+article(what)+" "+what, "", value); ok {
			return cmd
		}
		if known := schema.GetNames(); len(known) > 0 {
			var choices []tui.Choice
			for _, option := range known {
				if _, taken := held()[option.GetValue()]; !taken {
					choices = append(choices, tui.Choice{ID: option.GetValue(), Title: cmp.Or(option.GetTitle(), option.GetValue()), Detail: option.GetDescription()})
				}
			}
			if len(choices) == 0 {
				return s.hub.Say("Every "+what+" is in the list already.", cards.NoteInfo)
			}
			return flow.Pick("", choices, "", func(choice tui.Choice) tea.Cmd { return value(choice.ID) })
		}
		name := nameField(schema, what, func(typed string) string {
			if have, taken := holding(schema, held(), strings.TrimSpace(typed)); taken {
				return "There is " + article(what) + " " + what + " named " + said(have) + " already."
			}
			return ""
		})
		return flow.Ask("", []cards.Field{name}, "", func(values map[string]string) tea.Cmd {
			return value(strings.TrimSpace(values["name"]))
		})
	}
	view = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   setting.GetTitle(),
		Glyph:   t.Glyphs.Settings,
		Key:     "setting:" + setting.GetKey(),
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Intro:   func() []string { return opening(setting.GetDescription()) },
		Columns: []render.Column{{}, {Flex: 1}},
		Rows: func() [][]string {
			entries := held()
			names = slices.Sorted(maps.Keys(entries))
			rows := make([][]string, len(names), len(names)+1)
			for i, name := range names {
				rows[i] = []string{said(name), render.Dim(fieldWords(field, entries[name]), t)}
			}
			return append(rows, []string{"Add " + article(what) + " " + what, render.Dim(t.Glyphs.Forward, t)})
		},
		Free: map[string]bool{"hub.add": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			switch {
			case i < 0:
				return []wm.Hint{{Action: "hub.add"}}
			case i >= len(names):
				return []wm.Hint{{Action: "hub.use", Label: "add"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "change"}, {Action: "hub.rename", Label: "rename"}, {Action: "hub.add"},
				{Action: "hub.remove"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i >= len(names) {
					return add()
				}
				name := names[i]
				return s.hub.Push(s.entry(schema, said(name), held()[name], false, put(name)))
			},
			"hub.add": func(*cards.List, int) tea.Cmd { return add() },
			// Rename changes the entry name in place and keeps the entry position, comments and value from the settings file unchanged,
			// including a secret and any variable references. Where names ignore case, the new name may differ only in case
			"hub.rename": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(names) {
					return nil
				}
				return s.renameEntry(setting, schema, "", names[i], held, nil, func(to string) { view.Select(slices.Index(names, to)) })
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if i >= len(names) {
					return nil
				}
				name := names[i]
				l.Confirm(cards.Question{Text: "Remove " + said(name) + "?", Verb: "Remove", Deletes: true},
					func() tea.Cmd { return s.write(setting, "", name, nil, nil, "Removed "+said(name)+".") })
				return nil
			},
		},
	})
	s.views.Add(view)
	return view
}

// keepEntry saves one table entry under its own key, reports what was created, then runs then.
func (s *settings) keepEntry(setting *configv1.Setting, name string, value any, told string, then func()) tea.Cmd {
	if strings.Contains(name, ".") {
		return s.write(setting, "", name, value, nil, told)
	}
	encoded, err := encode(value)
	if err != nil {
		return s.fail(lang.Reason(err))
	}
	return s.keep(setting, map[string]string{setting.GetKey() + "." + name: encoded}, nil, false, told, then)
}

// entryName returns the table entry name that the user sees: the title that the schema gives the name, then, for a top-level entry, the
// title that the setting or its picker shows for the named thing, and otherwise the name unchanged
func (s *settings) entryName(setting *configv1.Setting, schema *configv1.Entry, name string, top bool) string {
	for _, known := range schema.GetNames() {
		if known.GetValue() == name && known.GetTitle() != "" {
			return known.GetTitle()
		}
	}
	if top {
		for _, known := range setting.GetNames() {
			if known.GetValue() == name && known.GetTitle() != "" {
				return known.GetTitle()
			}
		}
		if picker, ok := s.kit.Picker(setting.GetPicks()); ok && picker.Shown != nil {
			key := setting.GetKey()
			if said := picker.Shown(tui.Ask{Key: key, Values: map[string]string{key: strconv.Quote(name)}, Profile: s.named}); said != "" {
				return said
			}
		}
	}
	return name
}

// pickName opens the picker that lists names for table entries and passes the picked name to done. It returns false when the table has
// free names, so the caller asks for a name in a field
func (s *settings) pickName(setting *configv1.Setting, title, verb string, done func(name string) tea.Cmd) (tea.Cmd, bool) {
	picker, ok := s.kit.Picker(setting.GetPicks())
	if !ok {
		return nil, false
	}
	key := setting.GetKey()
	ask := tui.Ask{Title: title, Key: key, Values: map[string]string{key: setting.GetValue()},
		Profile: s.named, Verb: verb, Done: func(values map[string]string) tea.Cmd {
			if name := strings.TrimSpace(text(values[key])); name != "" {
				return done(name)
			}
			return nil
		}}
	return picker.Open(s.kit, s.hub, ask), true
}
