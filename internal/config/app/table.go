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

// noun returns the singular noun for one table entry, defaulting to "entry".
func noun(setting *configv1.Setting) string {
	if name := setting.GetEntry().GetNoun(); name != "" {
		return name
	}
	return "entry"
}

// entries lists table entries by name for editing, renaming, adding, or removing; path drills into an untyped map entry.
// Entries edit via declared fields, inline text, a nested map list, or a dedicated page for multi-field objects.
func (s *settings) entries(setting *configv1.Setting, path string) *cards.List {
	t := s.kit.Env.Theme
	schema := setting.GetEntry()
	if path != "" {
		schema = nil
	}
	// Table values are decoded once per stored string and shared, so callers must copy before mutating.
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
	// Multi-field entries open their own page with one row per field.
	thing := path == "" && things(setting)
	inHand := func(name string) { view.Select(slices.Index(names, name)) }
	open := func(name string, adding bool) tea.Cmd {
		if thing {
			return s.hub.Push(s.thing(setting, name, inHand))
		}
		value := held()[name]
		// Untyped map entries open a nested entries list.
		if group, grouped := value.(map[string]any); grouped && len(schema.GetFields()) == 0 && group != nil && !strings.Contains(name, ".") {
			return s.hub.Push(s.entries(setting, strings.TrimPrefix(path+"."+name, ".")))
		}
		put := func(next any, from wm.Card, told string) tea.Cmd {
			return s.write(setting, path, name, next, from, told)
		}
		// Record-list entries open a record list view.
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
		// Tables with picker-backed keys pick entry names from the picker at the top level; nested keys are free-form.
		if path == "" {
			if cmd, ok := s.pickName(setting, adding, "", func(name string) tea.Cmd {
				_, taken := held()[name]
				return open(name, !taken)
			}); ok {
				return cmd
			}
		}
		// Offer only preset names not yet present in the table.
		if known := schema.GetNames(); len(known) > 0 {
			var choices []tui.Choice
			for _, option := range known {
				if _, taken := held()[option.GetValue()]; !taken {
					choices = append(choices, tui.Choice{ID: option.GetValue(), Title: cmp.Or(option.GetTitle(), option.GetValue()), Detail: option.GetDescription()})
				}
			}
			if len(choices) == 0 {
				return s.hub.Say("Every "+what+" is already in the list.", cards.NoteInfo)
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
			// Multi-field entries rename on their own page; other entries edit and rename inline.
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
// held reads the current map, and put writes the updated map back to the form.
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
				return strs.Capital(article(what)) + " " + what + " named " + said(have) + " already exists."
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

// groupWords summarizes the entry count of a group field.
func groupWords(field *configv1.Setting, value string) string {
	group, _ := entryValue(value).(map[string]any)
	if len(group) == 0 {
		return ""
	}
	return strs.Count(len(group), noun(field))
}

// nameField builds the form field for a table entry name, validating key-segment syntax and duplicates via check.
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

// holding finds the existing table key matching name (case-insensitively if configured), returning false if missing.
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

// write saves or removes (nil value) a single table entry by key so locked entries fail individually without rewriting sibling entries.
// Entries with dots in their names must be written as part of the full table because dots separate key segments.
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

// cloned returns a shallow copy of group, or an empty map if group is nil.
func cloned(group map[string]any) map[string]any {
	if group == nil {
		return map[string]any{}
	}
	return maps.Clone(group)
}

// entry opens the edit form for a table entry or record titled said, omitting blank non-secret fields and leaving blank secrets unchanged.
// Unchanged fields retain their existing values so put writes only modified fields.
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
		// Option lists pick items via the option picker.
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
					// Nested maps containing masked secrets must be edited directly in config files.
					return s.hub.Say(declared.GetTitle()+" cannot be changed here because it contains saved secrets. Edit it in Settings files.",
						cards.NoteInfo)
				case kind == configv1.Kind_KIND_TABLE && declared.GetEntry() != nil:
					// Declared group fields open the nested entries editor.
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
			// Leave unchanged existing fields untouched so the service preserves original file formatting and comments.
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

// titles joins option titles for list values using named options.
func titles(field *configv1.Setting, values []string) string {
	said := make([]string, len(values))
	for i, value := range values {
		said[i] = title(field, value)
	}
	return strings.Join(said, ", ")
}

// fieldWords summarizes a declared entry field's value, masking saved secrets while showing variable references and option titles.
func fieldWords(field *configv1.Setting, value any) string {
	text, _ := value.(string)
	switch items, listed := value.([]any); {
	case field.GetSecret() && config.Reference(text):
		// Variable references are safe to display verbatim.
		return text
	case field.GetSecret() && kept(value):
		return config.Hidden
	case field.GetSecret():
		return ""
	case listed && (len(field.GetOptions()) > 0 || len(field.GetNames()) > 0) && len(items) > 0:
		values := make([]string, len(items))
		for i, item := range items {
			values[i] = fmt.Sprint(item)
		}
		return titles(field, values)
	}
	return entryWords(value)
}

// recorded reports whether a list setting or field contains structured records rather than strings.
func recorded(setting *configv1.Setting) bool {
	return setting.GetKind() == configv1.Kind_KIND_LIST && len(setting.GetEntry().GetFields()) > 0
}

// kept reports whether a secret value is set (sent masked by the service).
func kept(value any) bool {
	text, isText := value.(string)
	return value != nil && (!isText || text != "")
}

// masks reports whether value contains any masked saved secret according to setting's schema.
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

// entryMasks reports whether a table entry or record has a saved secret in any schema-marked field (matching keys case-insensitively).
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

// heldAt reads a declared (possibly dotted) field value from entry using case-insensitive key lookup, returning nil if missing.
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

// putAt returns a copy of entry with value set at a possibly dotted key, deleting the key (and empty parent groups) when value is nil.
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

// heldWords summarizes the entry or value count of a group or record list field.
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

// records displays a list of structured records for editing, adding, and removing on the hub.
// held reads the current slice, and put writes the updated slice back.
func (s *settings) records(key, heading, about string, schema *configv1.Entry, held func() []any, put func(next []any, from wm.Card, told string) tea.Cmd) *cards.List {
	t := s.kit.Env.Theme
	what := cmp.Or(schema.GetNoun(), "entry")
	// named labels each record by its non-secret first field if non-empty, falling back to the noun and 1-based index.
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

// entryField builds a form field initialized with the entry's value, description, help, and unit; empty fields are omitted on save.
func entryField(field *configv1.Setting, id string, value any) cards.Field {
	// Select the default value for omitted fields unless following another setting or empty by default.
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
		// Saved secrets are never displayed; leaving the field empty preserves the existing secret.
		if kept(value) {
			out.Required = false
		}
	case masks(field, value):
		// Nested maps containing saved secrets are summarized read-only rather than editable as text.
		out.Kind, out.Picked, out.Value = cards.FieldChoice, true, entryText(value)
		out.Says = func(string) string { return heldWords(field, value) }
	case field.GetKind() == configv1.Kind_KIND_TOGGLE:
		out.Kind = cards.FieldBool
		on, _ := value.(bool)
		out.Value = strconv.FormatBool(on)
	case field.GetKind() == configv1.Kind_KIND_CHOICE:
		// Clearing a choice omits the field from the entry.
		out.Kind, out.Unset = cards.FieldChoice, !field.GetNeed()
		out.Value, _ = value.(string)
		for _, option := range field.GetOptions() {
			out.Choices = append(out.Choices, cards.Choice{Value: option.GetValue(), Label: title(field, option.GetValue()), Meaning: option.GetDescription()})
		}
	case field.GetKind() == configv1.Kind_KIND_LIST:
		// Lists use the form list editor; named options use checkboxes and free lists use items or a picker.
		out.Kind, out.Value, out.Ordered = cards.FieldList, fieldInput(field, value), field.GetOrdered()
		out.Adding, out.Choices = adds(field.GetEntry().GetNoun(), field.GetTitle()), optionChoices(field)
	case field.GetKind() == configv1.Kind_KIND_NUMBER, field.GetKind() == configv1.Kind_KIND_DURATION:
		// Numeric, share, size, and duration inputs use their respective setting formats.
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

// fieldInput formats an entry's existing value for display in entryField.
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

// defaultOf returns the default display text for an entry field, or nil for followers, secrets, and empty defaults.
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

// fieldValue parses a form field value back into the entry field type, omitting empty fields and preserving masked secrets or maps with secrets.
func fieldValue(field *configv1.Setting, typed string, had any) any {
	typed = strings.TrimSpace(typed)
	// Leave omitted fields unset when unchanged from the preselected default.
	opened := had
	if def := defaultOf(field); had == nil && def != nil {
		if typed == fieldInput(field, def) {
			return nil
		}
		opened = def
	}
	switch {
	case field.GetKind() == configv1.Kind_KIND_TOGGLE:
		// Omit booleans left at their default value.
		if on, _ := decode(field.GetDefaultValue()).(bool); on == (typed == "true") {
			return nil
		}
		return typed == "true"
	case typed == "" && field.GetSecret():
		return had
	case !field.GetSecret() && masks(field, had) && typed == entryText(had):
		// Return unchanged maps with saved secrets so the service preserves masked secret fields.
		return had
	case typed == "":
		return nil
	}
	switch field.GetKind() {
	case configv1.Kind_KIND_NUMBER, configv1.Kind_KIND_DURATION:
		// Preserve the initial list formatting tag.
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

// summary formats a short preview of an entry's fields or value for list rows.
func summary(schema *configv1.Entry, value any) string {
	// Record-list entries display only the record count.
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

// entryText formats an untyped entry value as editable text (empty for nil, strings verbatim, other values as JSON).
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

// entryValue parses edited entry text as JSON if valid, otherwise as a raw string.
func entryValue(text string) any {
	var value any
	if json.Unmarshal([]byte(text), &value) == nil {
		return value
	}
	return strings.TrimSpace(text)
}

// entryWords formats an entry value concisely for row previews.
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

// single reports whether a table has a single unnamed scalar field (such as headers or variables).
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

// pairs lists single-value table entries for editing, renaming, adding via a two-step flow, and removing.
func (s *settings) pairs(setting *configv1.Setting) *cards.List {
	t := s.kit.Env.Theme
	schema := setting.GetEntry()
	field := schema.GetFields()[0]
	what := noun(setting)
	// Table values are decoded once per stored string and shared, so callers must copy before mutating.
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
			// Prompt for the entry value using the chosen entry name.
			asked.Label, asked.Required = said(name), true
			return flow.Ask("", []cards.Field{asked}, "Add", func(values map[string]string) tea.Cmd {
				kept := fieldValue(field, values["value"], nil)
				// Select the newly saved entry in the list.
				return tea.Batch(flow.End(), s.keepEntry(setting, name, kept, "Added "+said(name)+".", func() { view.Select(slices.Index(names, name)) }))
			})
		}
		// Tables with picker-backed names choose from the picker.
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
				return s.hub.Say("Every "+what+" is already in the list.", cards.NoteInfo)
			}
			return flow.Pick("", choices, "", func(choice tui.Choice) tea.Cmd { return value(choice.ID) })
		}
		name := nameField(schema, what, func(typed string) string {
			if have, taken := holding(schema, held(), strings.TrimSpace(typed)); taken {
				return strs.Capital(article(what)) + " " + what + " named " + said(have) + " already exists."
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
			// Rename updates the key in place while preserving position, comments, value, secrets, and variable references.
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

// keepEntry writes a single table entry by key and runs then after confirmation.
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

// entryName returns the display title for a table entry from schema options, setting options, picker formatting, or the raw name.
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

// pickName opens a picker for tables with preset item names, or returns false if entry names are free-form.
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
