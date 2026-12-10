package cards

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Item change kinds reported to ItemsSpec.Store.
const (
	ItemAdded   = "added"
	ItemRemoved = "removed"
	ItemChanged = "changed"
	ItemMoved   = "moved"
)

// ItemsChange describes a list item mutation; To is the new index for ItemMoved.
type ItemsChange struct {
	Kind      string
	Item, Was string
	To        int
}

// ItemsSpec configures a list item editor card for a setting or form field.
type ItemsSpec struct {
	Title, Glyph, Key string
	// Intro returns static lines displayed above the item list; its row count at a given width is preserved.
	Intro func() []string
	// Adding is the label for the row that appends a new item (e.g., "Add a skill").
	Adding string
	// Ordered enables reordering items up and down.
	Ordered bool
	// Choices returns known items to toggle via checkboxes; when nil, items are entered or prompted individually.
	Choices func() []Choice
	// Held returns the current list items.
	Held func() []string
	// Store persists updated items and invokes then on completion.
	Store func(items []string, change ItemsChange, then func()) tea.Cmd
	// Words formats an item for display; defaults to the raw item string.
	Words func(item string) string
	// Detail returns detail lines for item at index at of total count.
	Detail func(item string, at, of int) []string
	// Ask prompts for a single item using a custom UI (such as a picker); when nil, a text form is used.
	Ask func(heading, was string, done func(item string) tea.Cmd) tea.Cmd
	// Field configures the text input field used when Ask is nil.
	Field Field
}

// ItemsValue encodes items as a JSON array string, or empty string if empty.
func ItemsValue(items []string) string {
	if len(items) == 0 {
		return ""
	}
	data, _ := json.Marshal(items)
	return string(data)
}

// ItemsOf decodes a list field value from JSON array or comma-separated text.
func ItemsOf(value string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	var items []string
	if strings.HasPrefix(value, "[") && json.Unmarshal([]byte(value), &items) == nil {
		return items
	}
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}
	return items
}

// NewItems builds an item editor list card using checkboxes when Choices is set, or free-form entry otherwise.
func NewItems(env *Env, spec ItemsSpec) *List {
	if spec.Words == nil {
		spec.Words = func(item string) string { return item }
	}
	if spec.Choices != nil {
		return tickItems(env, spec)
	}
	return freeItems(env, spec)
}

// itemRows caches built list rows for the current items, choices, and theme.
type itemRows struct {
	key  string
	look theme.ID
	rows [][]string
}

// of returns cached rows for key, rebuilding via build when key changes.
func (r *itemRows) of(key string, build func() [][]string) [][]string {
	if r.rows == nil || r.key != key {
		r.key, r.rows = key, build()
	}
	return r.rows
}

// freeItems builds an item editor for adding, editing, removing, and reordering custom items.
func freeItems(env *Env, spec ItemsSpec) *List {
	adding := cmp.Or(spec.Adding, lang.T("Add an item"))
	var shown []string
	var made itemRows
	var view *List
	keep := func(items []string, change ItemsChange, inHand string) tea.Cmd {
		return spec.Store(items, change, func() {
			view.Refresh()
			view.Select(slices.Index(shown, inHand))
		})
	}
	// ask prompts for a single item via spec.Ask or a fallback form; was is the item being edited, or empty.
	ask := func(heading, was string, done func(item string) tea.Cmd) tea.Cmd {
		taken := func(item string) bool { return item != was && slices.Contains(spec.Held(), item) }
		if spec.Ask != nil {
			return spec.Ask(heading, was, func(item string) tea.Cmd {
				switch {
				case item == "" || item == was:
					return nil
				case taken(item):
					return wm.Notify(lang.T("%s is already in the list.", spec.Words(item)), wm.Info)
				}
				return done(item)
			})
		}
		fd := spec.Field
		fd.ID, fd.Kind, fd.Value, fd.Select, fd.Required = "item", FieldText, was, was != "", true
		fd.Label = cmp.Or(fd.Label, spec.Title)
		one := fd.Check
		fd.Check = func(typed string) string {
			typed = strings.TrimSpace(typed)
			switch {
			case taken(typed):
				return lang.T("%s is already in the list.", spec.Words(typed))
			case one != nil:
				return one(typed)
			}
			return ""
		}
		var form *Form
		form = NewForm(env, FormSpec{Title: heading, Fields: []Field{fd}, Submit: lang.T("Done"),
			Done: func(_ *Form, values map[string]string) tea.Cmd {
				item := strings.TrimSpace(values["item"])
				if item == was {
					return leave(form)
				}
				return tea.Batch(leave(form), done(item))
			}})
		return stack(view, form)
	}
	add := func() tea.Cmd {
		return ask(adding, "", func(item string) tea.Cmd {
			return keep(append(slices.Clone(spec.Held()), item), ItemsChange{Kind: ItemAdded, Item: item}, item)
		})
	}
	// move shifts item i by step (-1 or +1) when Ordered is enabled.
	move := func(i, step int) tea.Cmd {
		items := slices.Clone(spec.Held())
		to := i + step
		if !spec.Ordered || i < 0 || i >= len(items) || to < 0 || to >= len(items) {
			return nil
		}
		items[i], items[to] = items[to], items[i]
		return keep(items, ItemsChange{Kind: ItemMoved, Item: items[to], To: to}, items[to])
	}
	view = NewList(env, ListSpec{
		Title:   spec.Title,
		Glyph:   spec.Glyph,
		Key:     spec.Key,
		Context: HubContext,
		Primary: "hub.use",
		Pick:    true,
		Intro:   spec.Intro,
		Columns: []render.Column{{Flex: 1}},
		Rows: func() [][]string {
			shown = spec.Held()
			// Rebuild rows when the theme changes because the add-row glyph is theme-styled.
			t := env.Theme
			if made.look != t.ID() {
				made.look, made.rows = t.ID(), nil
			}
			return made.of(strings.Join(shown, "\x00"), func() [][]string {
				rows := make([][]string, len(shown), len(shown)+1)
				for i, item := range shown {
					rows[i] = []string{spec.Words(item)}
				}
				return append(rows, []string{adding + " " + render.Dim(t.Glyphs.Forward, t)})
			})
		},
		Words: func(i int) string {
			if i < len(shown) {
				return shown[i]
			}
			return ""
		},
		Detail: func(i int) []string {
			if spec.Detail == nil || i >= len(shown) {
				return nil
			}
			return spec.Detail(shown[i], i, len(shown))
		},
		Free: map[string]bool{"hub.add": true},
		Hints: func(_ *List, i int) []wm.Hint {
			switch {
			case i < 0:
				return []wm.Hint{{Action: "hub.add"}}
			case i >= len(shown):
				// The add row describes Enter's action directly, so keep the default action label.
				return []wm.Hint{{Action: "hub.use"}}
			}
			hints := []wm.Hint{{Action: "hub.use", Label: lang.T("change")}}
			if spec.Ordered && i > 0 {
				hints = append(hints, wm.Hint{Action: "hub.up"})
			}
			if spec.Ordered && i < len(shown)-1 {
				hints = append(hints, wm.Hint{Action: "hub.down"})
			}
			return append(hints, wm.Hint{Action: "hub.add"}, wm.Hint{Action: "hub.remove"})
		},
		Actions: map[string]func(*List, int) tea.Cmd{
			"hub.use": func(_ *List, i int) tea.Cmd {
				if i >= len(shown) {
					return add()
				}
				was := shown[i]
				return ask(spec.Words(was), was, func(item string) tea.Cmd {
					items := slices.Clone(spec.Held())
					if at := slices.Index(items, was); at >= 0 {
						items[at] = item
					}
					return keep(items, ItemsChange{Kind: ItemChanged, Item: item, Was: was}, item)
				})
			},
			"hub.add":  func(*List, int) tea.Cmd { return add() },
			"hub.up":   func(_ *List, i int) tea.Cmd { return move(i, -1) },
			"hub.down": func(_ *List, i int) tea.Cmd { return move(i, 1) },
			"hub.remove": func(l *List, i int) tea.Cmd {
				if i < 0 || i >= len(shown) {
					return nil
				}
				item := shown[i]
				l.Confirm(Question{Text: lang.T("Remove %s?", spec.Words(item)), Verb: lang.T("Remove"), Deletes: true}, func() tea.Cmd {
					left := slices.DeleteFunc(slices.Clone(spec.Held()), func(have string) bool { return have == item })
					return keep(left, ItemsChange{Kind: ItemRemoved, Item: item}, "")
				})
				return nil
			},
		},
	})
	return view
}

// tickItems builds a checkbox item editor from Choices, keeping ticked items first when Ordered is enabled.
func tickItems(env *Env, spec ItemsSpec) *List {
	var order []string
	var meanings map[string]string
	var made itemRows
	var view *List
	keep := func(items []string, change ItemsChange, inHand string) tea.Cmd {
		return spec.Store(items, change, func() {
			view.Refresh()
			view.Select(slices.Index(order, inHand))
		})
	}
	view = NewList(env, ListSpec{
		Title:   spec.Title,
		Glyph:   spec.Glyph,
		Key:     spec.Key,
		Context: HubContext,
		Primary: "hub.use",
		Pick:    true,
		Intro:   spec.Intro,
		Columns: []render.Column{{}, {Flex: 1, Rank: render.Stays}},
		Rows: func() [][]string {
			held, choices := spec.Held(), spec.Choices()
			key := strings.Join(held, "\x00") + "\x01" + strings.Join(choiceValues(choices), "\x00")
			return made.of(key, func() [][]string {
				labels := make(map[string]string, len(choices))
				meanings = make(map[string]string, len(choices))
				for _, choice := range choices {
					labels[choice.Value], meanings[choice.Value] = cmp.Or(choice.Label, spec.Words(choice.Value)), choice.Meaning
				}
				order = order[:0]
				if spec.Ordered {
					order = append(order, held...)
				}
				for _, choice := range choices {
					if !slices.Contains(order, choice.Value) {
						order = append(order, choice.Value)
					}
				}
				for _, item := range held {
					if !slices.Contains(order, item) {
						order = append(order, item)
					}
				}
				rows := make([][]string, len(order))
				for i, value := range order {
					box := "[ ]"
					if slices.Contains(held, value) {
						box = "[x]"
					}
					rows[i] = []string{box, cmp.Or(labels[value], spec.Words(value))}
				}
				return rows
			})
		},
		Words:  func(i int) string { return meanings[order[i]] },
		Detail: func(i int) []string { return oneLine(meanings[order[i]]) },
		Empty:  func() string { return lang.T("No choices yet.") },
		Hints: func(_ *List, i int) []wm.Hint {
			if i < 0 || i >= len(order) {
				return nil
			}
			hints := []wm.Hint{{Action: "hub.use", Label: lang.T("change")}}
			if at := slices.Index(spec.Held(), order[i]); spec.Ordered && at >= 0 {
				if at > 0 {
					hints = append(hints, wm.Hint{Action: "hub.up"})
				}
				if at < len(spec.Held())-1 {
					hints = append(hints, wm.Hint{Action: "hub.down"})
				}
			}
			return hints
		},
		Actions: map[string]func(*List, int) tea.Cmd{
			"hub.use": func(_ *List, i int) tea.Cmd {
				value := order[i]
				items := slices.Clone(spec.Held())
				if at := slices.Index(items, value); at >= 0 {
					return keep(slices.Delete(items, at, at+1), ItemsChange{Kind: ItemRemoved, Item: value}, value)
				}
				items = append(items, value)
				if !spec.Ordered {
					items = inOrderOf(items, choiceValues(spec.Choices()))
				}
				return keep(items, ItemsChange{Kind: ItemAdded, Item: value}, value)
			},
			"hub.up":   func(_ *List, i int) tea.Cmd { return moveTicked(spec, order, i, -1, keep) },
			"hub.down": func(_ *List, i int) tea.Cmd { return moveTicked(spec, order, i, 1, keep) },
		},
	})
	view.ToggleDetail()
	return view
}

// moveTicked shifts the ticked item at order[i] by step among ticked items.
func moveTicked(spec ItemsSpec, order []string, i, step int, keep func([]string, ItemsChange, string) tea.Cmd) tea.Cmd {
	if !spec.Ordered || i < 0 || i >= len(order) {
		return nil
	}
	items := slices.Clone(spec.Held())
	at := slices.Index(items, order[i])
	to := at + step
	if at < 0 || to < 0 || to >= len(items) {
		return nil
	}
	items[at], items[to] = items[to], items[at]
	return keep(items, ItemsChange{Kind: ItemMoved, Item: items[to], To: to}, items[to])
}

// choiceValues extracts the Value field from each Choice.
func choiceValues(choices []Choice) []string {
	values := make([]string, len(choices))
	for i, choice := range choices {
		values[i] = choice.Value
	}
	return values
}

// inOrderOf sorts items to match the order of values, appending any unknown items afterward.
func inOrderOf(items, values []string) []string {
	out := make([]string, 0, len(items))
	for _, value := range values {
		if slices.Contains(items, value) {
			out = append(out, value)
		}
	}
	for _, item := range items {
		if !slices.Contains(out, item) {
			out = append(out, item)
		}
	}
	return out
}

// oneLine wraps a non-empty string into a single-element slice.
func oneLine(line string) []string {
	if line == "" {
		return nil
	}
	return []string{line}
}
