package tui

import (
	"cmp"
	"slices"
	"strings"
	"sync"

	tea "charm.land/bubbletea/v2"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Choice is one pick list row.
type Choice struct {
	ID    string
	Title string
	// Detail is shown in the detail pane when the choice is highlighted.
	Detail string
	// Group sets an optional section heading; choices sharing a Group are grouped together in order.
	Group string
	// Verb overrides the submit hint label when this choice is highlighted.
	Verb string
	// Every marks this choice as a select-all toggle in Flow.Mark lists (ignored by single-pick lists).
	Every bool
}

// Pick opens a filterable single-select list over hub (or a new overlay hub if nil) and invokes pick on selection.
func (k *Kit) Pick(hub *cards.Hub, title, verb string, choices []Choice, current string, pick func(choice Choice) tea.Cmd) tea.Cmd {
	return k.PickFrom(hub, title, nil, verb, choices, current, pick)
}

// PickFrom is Pick with intro lines displayed above the choice list.
func (k *Kit) PickFrom(hub *cards.Hub, title string, intro []string, verb string, choices []Choice, current string, pick func(choice Choice) tea.Cmd) tea.Cmd {
	return k.PickAsked(hub, Ask{}, title, intro, verb, choices, current, pick)
}

// Emptying binds the clear action to ask.Empty and closes list when current is non-empty.
func (k *Kit) Emptying(hub *cards.Hub, list wm.Card, ask Ask, current string) {
	if empty := ask.Empty; hub != nil && empty != nil && current != "" {
		hub.Empties(list, func() tea.Cmd {
			// Dismiss the entire overlay hub if list is its root card.
			if hub.Root() == list {
				return tea.Batch(k.WM.DismissCard(hub), empty())
			}
			return tea.Batch(hub.Close(list), empty())
		})
	}
}

// PickAsked is PickFrom configured from a picker Ask, binding ask.Empty when current is non-empty and ask.Closed when dismissed.
func (k *Kit) PickAsked(hub *cards.Hub, ask Ask, title string, intro []string, verb string, choices []Choice, current string,
	pick func(choice Choice) tea.Cmd) tea.Cmd {
	own := hub == nil
	settled := false
	var view wm.Card
	leave := func() tea.Cmd {
		if own {
			return k.WM.DismissCard(hub)
		}
		return hub.Close(view)
	}
	closeUnpicked := func() tea.Cmd {
		if settled || ask.Closed == nil {
			return nil
		}
		settled = true
		return ask.Closed()
	}
	list := k.choices(title, intro, verb, choices, current, func(choice Choice) tea.Cmd {
		if settled {
			return leave()
		}
		settled = true
		return tea.Batch(leave(), pick(choice))
	})
	view = list
	if !own && ask.Closed != nil {
		view = &pickView{List: list, left: closeUnpicked}
	}
	var cmd tea.Cmd
	if own {
		hub = k.Hub(list.Key(), view)
		if ask.Closed != nil {
			hub.OnClose(closeUnpicked)
		}
		cmd = k.WM.ShowOverlay(hub)
	} else {
		cmd = hub.Push(view)
	}
	if empty := ask.Empty; empty != nil && current != "" {
		hub.Empties(view, func() tea.Cmd {
			if settled {
				return leave()
			}
			settled = true
			return tea.Batch(leave(), empty())
		})
	}
	return cmd
}

// PickField opens a choice list for a form field and commits the selection (or clears it if Unset is true).
func (k *Kit) PickField(hub *cards.Hub, form *cards.Form, field cards.Field) tea.Cmd {
	choices := make([]Choice, len(field.Choices))
	for i, choice := range field.Choices {
		choices[i] = Choice{ID: choice.Value, Title: choice.Label, Detail: choice.Meaning}
	}
	var ask Ask
	if field.Unset {
		ask.Empty = func() tea.Cmd { return form.Commit(field.ID, "") }
	}
	return k.PickAsked(hub, ask, field.Label, nil, lang.T("choose"), choices, form.Value(field.ID), func(choice Choice) tea.Cmd {
		return form.Commit(field.ID, choice.ID)
	})
}

// pickView wraps a choice list pushed onto a shared hub so ask.Closed runs when the view is popped without a choice.
type pickView struct {
	*cards.List
	left func() tea.Cmd
}

func (p *pickView) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	_, cmd := p.List.Update(msg)
	return p, cmd
}

func (p *pickView) Closed() tea.Cmd {
	var cmds []tea.Cmd
	if cmd := p.List.Closed(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if p.left != nil {
		cmds = append(cmds, p.left())
	}
	return tea.Batch(cmds...)
}

// choices builds a single-select list card for choices with current pre-selected.
func (k *Kit) choices(title string, intro []string, verb string, choices []Choice, current string, pick func(choice Choice) tea.Cmd) *cards.List {
	var rows [][]string
	var look theme.ID
	list := k.choiceList(intro, choices, cards.ListSpec{
		Title: title,
		Key:   "pick:" + title,
		// Cache rows per theme ID so unchanged slices skip re-layout.
		Rows: func() [][]string {
			if rows != nil && look == k.Env.Theme.ID() {
				return rows
			}
			look, rows = k.Env.Theme.ID(), make([][]string, len(choices))
			for i, choice := range choices {
				rows[i] = []string{k.Mark(current != "", choice.ID == current), choice.Title}
			}
			return rows
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 {
				return nil
			}
			return []wm.Hint{{Action: "hub.use", Label: cmp.Or(strings.ToLower(choices[i].Verb), verb)}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd { return pick(choices[i]) },
		},
	})
	for i, choice := range choices {
		if choice.ID == current {
			list.Select(i)
		}
	}
	return list
}

// choiceList builds a filterable list card with detail pane, optional intro, and optional group headings.
func (k *Kit) choiceList(intro []string, choices []Choice, spec cards.ListSpec) *cards.List {
	if len(intro) > 0 {
		spec.Intro = func() []string { return intro }
	}
	if slices.ContainsFunc(choices, func(choice Choice) bool { return choice.Group != "" }) {
		spec.Group = func(i int) string { return choices[i].Group }
	}
	spec.Context, spec.Primary, spec.Pick = cards.HubContext, "hub.use", true
	spec.Columns = []render.Column{{}, {Flex: 1, Rank: render.Stays}}
	spec.Detail = func(i int) []string {
		if choices[i].Detail == "" {
			return nil
		}
		return []string{choices[i].Detail}
	}
	spec.Empty = func() string { return lang.T("No choices yet.") }
	list := cards.NewList(k.Env, spec)
	list.ToggleDetail()
	list.Refresh()
	return list
}

// Picker provides a custom selection UI for settings sharing a Picks kind.
type Picker struct {
	// Open opens the pick list over the hub.
	Open func(kit *Kit, hub *cards.Hub, ask Ask) tea.Cmd
	// Beside returns companion setting keys configured alongside key on the same row, or nil if single-key.
	Beside func(key string) []string
	// Shown formats the summary text for the current values, falling back to the raw setting text when nil or empty.
	Shown func(ask Ask) string
}

// Ask is a request to a picker.
type Ask struct {
	Title string
	Intro []string
	// Key is the target setting key, or empty for non-setting picker invocations.
	Key string
	// Values maps key and any companion keys to their current YAML values.
	Values map[string]string
	// Profile specifies the target profile, defaulting to the active profile when empty.
	Profile string
	// Of narrows the choices (e.g. a provider name for model pickers), or lists all items when empty.
	Of string
	// Item indicates selection of a single element for a list setting, passed in and out under Key.
	Item bool
	// Verb overrides the submit button label (defaulting to Choose).
	Verb string
	// Done receives updated YAML values by key (null restores defaults) and persists them.
	Done func(values map[string]string) tea.Cmd
	// Empty stores the setting's empty value. It is nil when the setting can't be left empty.
	Empty func() tea.Cmd
	// Closed runs when the choice list is dismissed or replaced without choosing an entry.
	Closed func() tea.Cmd
}

// heldTexts caches decoded YAML scalar strings keyed by raw YAML input.
var heldTexts = struct {
	sync.Mutex
	read map[string]heldText
}{}

type heldText struct {
	text string
	ok   bool
}

// heldKept caps heldTexts entries before resetting the cache.
const heldKept = 1024

// Held decodes and caches a YAML string scalar, returning false if value is not a string.
func Held(value string) (string, bool) {
	if value == "" {
		return "", true
	}
	heldTexts.Lock()
	kept, known := heldTexts.read[value]
	heldTexts.Unlock()
	if known {
		return kept.text, kept.ok
	}
	var text string
	ok := yaml.Unmarshal([]byte(value), &text) == nil
	if !ok {
		text = ""
	}
	heldTexts.Lock()
	if heldTexts.read == nil || len(heldTexts.read) >= heldKept {
		heldTexts.read = map[string]heldText{}
	}
	heldTexts.read[value] = heldText{text: text, ok: ok}
	heldTexts.Unlock()
	return text, ok
}

// Mark returns a filled or hollow indicator glyph when marked is true, or empty string otherwise.
func (k *Kit) Mark(marked, on bool) string {
	switch {
	case !marked:
		return ""
	case on:
		return k.Env.Theme.Glyphs.Live
	}
	return render.Dim(k.Env.Theme.Glyphs.Hollow, k.Env.Theme)
}

// Ask pushes a single-field form requiring a non-empty response and passes the trimmed value to done.
func (k *Kit) Ask(hub *cards.Hub, title string, field cards.Field, submit string, done func(text string) tea.Cmd) tea.Cmd {
	return k.ask(hub, title, field, submit, true, done, nil)
}

// AskAny is like Ask but allows an empty response.
func (k *Kit) AskAny(hub *cards.Hub, title string, field cards.Field, submit string, done func(text string) tea.Cmd) tea.Cmd {
	return k.ask(hub, title, field, submit, false, done, nil)
}

// AskOr is like Ask but invokes left if the form is dismissed without submitting.
func (k *Kit) AskOr(hub *cards.Hub, title string, field cards.Field, submit string, done func(text string) tea.Cmd, left func() tea.Cmd) tea.Cmd {
	return k.ask(hub, title, field, submit, true, done, left)
}

// AskAnyOr is like AskAny but invokes left if the form is dismissed without submitting.
func (k *Kit) AskAnyOr(hub *cards.Hub, title string, field cards.Field, submit string, done func(text string) tea.Cmd, left func() tea.Cmd) tea.Cmd {
	return k.ask(hub, title, field, submit, false, done, left)
}

// ask pushes a single-field question form over the hub, requiring a non-empty response when required is true.
func (k *Kit) ask(hub *cards.Hub, title string, field cards.Field, submit string, required bool, done func(text string) tea.Cmd, left func() tea.Cmd) tea.Cmd {
	field.ID, field.Required = "answer", required
	// Guard with settled because dismissing a dialog can trigger Closed more than once.
	settled := false
	var form *cards.Form
	form = cards.NewForm(k.Env, cards.FormSpec{
		Title:  title,
		Fields: []cards.Field{field},
		Submit: submit,
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			if settled {
				return hub.Close(form)
			}
			settled = true
			return tea.Batch(hub.Close(form), done(strings.TrimSpace(values["answer"])))
		},
		Closed: func(*cards.Form) tea.Cmd {
			if settled || left == nil {
				return nil
			}
			settled = true
			return left()
		},
	})
	return hub.Push(form)
}

// Call executes call off the UI loop, then invokes then on the UI loop or raises an error toast on failure.
func Call[R any](hub *cards.Hub, call func() (R, error), then func(result R) tea.Cmd) tea.Cmd {
	return Async(func() func() tea.Cmd {
		result, err := call()
		return func() tea.Cmd {
			if err != nil {
				return hub.Fail(lang.Reason(err))
			}
			return then(result)
		}
	})
}

// Waiting returns placeholder text for an empty list: a failure message on error, cards.Loading while loading, or none.
func Waiting(loaded bool, err error, none string) string {
	switch {
	case err != nil:
		return lang.T("Loading failed.")
	case !loaded:
		return cards.Loading
	}
	return none
}
