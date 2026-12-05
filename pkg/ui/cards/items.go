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

// Kinds of change to a list's items, which the list's owner words in its own way
const (
	ItemAdded   = "added"
	ItemRemoved = "removed"
	ItemChanged = "changed"
	ItemMoved   = "moved"
)

// ItemsChange tells one change to a list's items.
// Item is the item added, removed, moved or changed to, Was the old item, and To the new place.
type ItemsChange struct {
	Kind      string
	Item, Was string
	To        int
}

// ItemsSpec describes an item editor for a list setting or a form's list field.
type ItemsSpec struct {
	Title, Glyph, Key string
	// Intro returns the lines above the items, such as a sentence on the list's purpose. The lines must not change while the editor is
	// open, like a list's Intro lines.
	Intro func() []string
	// Adding is what the add row says, such as "Add a skill".
	Adding string
	// Ordered lets the selected item move up and down.
	Ordered bool
	// Choices returns the known set the user ticks items from, typing to filter.
	// Without it, each item is typed or asked for.
	Choices func() []Choice
	// Held returns the list's items now.
	Held func() []string
	// Store keeps the items, then runs then.
	Store func(items []string, change ItemsChange, then func()) tea.Cmd
	// Words returns how an item reads. Without it, the item reads as itself.
	Words func(item string) string
	// Detail returns the lines under an item at place at, among of items.
	Detail func(item string, at, of int) []string
	// Ask asks for one item the owner's way, such as with a picker.
	// Without it, the user types the item into Field.
	Ask func(heading, was string, done func(item string) tea.Cmd) tea.Cmd
	// Field is the field the user types one item into.
	Field Field
}

// ItemsValue returns a list field's value for the items: a JSON list, or empty text.
func ItemsValue(items []string) string {
	if len(items) == 0 {
		return ""
	}
	data, _ := json.Marshal(items)
	return string(data)
}

// ItemsOf returns the items in a list field's value.
// Text that is not a JSON list splits at its commas, like a typed list.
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

// NewItems returns an item editor for a list, shown over a hub.
// The user ticks items from a known set, several at once, and typing filters them.
// Any other item is typed or asked for, changed, removed, and moved where order matters.
func NewItems(env *Env, spec ItemsSpec) *List {
	if spec.Words == nil {
		spec.Words = func(item string) string { return item }
	}
	if spec.Choices != nil {
		return tickItems(env, spec)
	}
	return freeItems(env, spec)
}

// itemRows keeps an item editor's rows as last made, and the theme they were painted in.
// It makes them again only when the items, the choices or the theme change.
type itemRows struct {
	key  string
	look theme.ID
	rows [][]string
}

// of returns the rows made for key. Build makes them again once key changes.
func (r *itemRows) of(key string, build func() [][]string) [][]string {
	if r.rows == nil || r.key != key {
		r.key, r.rows = key, build()
	}
	return r.rows
}

// freeItems is an editor of items typed or asked for one at a time.
// Its last row adds an item, and it is selected while the list is empty.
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
	// ask gets one item the owner's way or from a typed field. Was is the item changed, or empty.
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
	// move moves the selected item one place, up for a step of -1, and keeps it selected.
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
			// The add row's mark is painted in the theme, so a theme change makes the rows again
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
				// The row says what enter does, so its button takes the key's own word.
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

// tickItems is an editor that ticks items from a known set, with a row for each choice.
// A held item that no choice names stays listed until it is unticked.
// An ordered list keeps ticked items first, in tick order, and moves them up and down.
// Any other list keeps its choices' order.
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

// moveTicked moves row i's ticked item one place among the ticked, up for a step of -1.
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

// choiceValues returns the values of the choices in order.
func choiceValues(choices []Choice) []string {
	values := make([]string, len(choices))
	for i, choice := range choices {
		values[i] = choice.Value
	}
	return values
}

// inOrderOf returns the items in the values' order, then the items missing from values.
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

// oneLine returns a one-line detail, and an empty detail for an empty line.
func oneLine(line string) []string {
	if line == "" {
		return nil
	}
	return []string{line}
}
