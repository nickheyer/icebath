package tui

import (
	"cmp"
	"errors"
	"slices"
	"strings"
	"sync"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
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
	// Detail describes the choice in the detail pane while the choice is selected, and never in the list
	Detail string
	// Group is the heading over the choice, and choices with one heading sit together in their given order. A list without headings leaves
	// it empty
	Group string
	// Verb is the button's word while the choice is selected, such as Add for a choice that ends a job while the others continue it. An
	// empty verb shows the list's own verb
	Verb string
	// Every says that the choice stands for all the other choices in a list to mark (Flow.Mark): marking it marks them all, and it shows
	// marked while they all are. A pick list ignores it
	Every bool
}

// Pick opens a list of choices by their titles over the hub, or in a new hub when hub is nil, with the current choice marked and each
// selected choice's detail in the detail pane. Enter or the button labeled verb runs pick with the selected choice and closes the list.
func (k *Kit) Pick(hub *cards.Hub, title, verb string, choices []Choice, current string, pick func(choice Choice) tea.Cmd) tea.Cmd {
	return k.PickFrom(hub, title, nil, verb, choices, current, pick)
}

// PickFrom is Pick with intro lines above the choices, which say what is being chosen when the title does not.
func (k *Kit) PickFrom(hub *cards.Hub, title string, intro []string, verb string, choices []Choice, current string, pick func(choice Choice) tea.Cmd) tea.Cmd {
	return k.PickAsked(hub, Ask{}, title, intro, verb, choices, current, pick)
}

// Emptying lets the empty key run the ask's Empty and close list, while list is on top of hub and current holds a choice.
// A picker that builds its own list calls it right after it pushes the list.
func (k *Kit) Emptying(hub *cards.Hub, list wm.Card, ask Ask, current string) {
	if empty := ask.Empty; hub != nil && empty != nil && current != "" {
		hub.Empties(list, func() tea.Cmd {
			// A list that is the hub's first view closes with the hub, because the hub is its dialog
			if hub.Root() == list {
				return tea.Batch(k.WM.DismissCard(hub), empty())
			}
			return tea.Batch(hub.Close(list), empty())
		})
	}
}

// PickAsked is PickFrom for a picker's ask. While the list is on top and a choice is held, the empty key runs the ask's Empty.
func (k *Kit) PickAsked(hub *cards.Hub, ask Ask, title string, intro []string, verb string, choices []Choice, current string,
	pick func(choice Choice) tea.Cmd) tea.Cmd {
	own := hub == nil
	var list *cards.List
	leave := func() tea.Cmd {
		if own {
			return k.WM.DismissCard(hub)
		}
		return hub.Close(list)
	}
	list = k.choices(title, intro, verb, choices, current, func(choice Choice) tea.Cmd { return tea.Batch(leave(), pick(choice)) })
	var cmd tea.Cmd
	if own {
		hub = k.Hub(list.Key(), list)
		cmd = k.WM.ShowOverlay(hub)
	} else {
		cmd = hub.Push(list)
	}
	if empty := ask.Empty; empty != nil && current != "" {
		hub.Empties(list, func() tea.Cmd { return tea.Batch(leave(), empty()) })
	}
	return cmd
}

// PickField opens a form's choice field's choices in a list over the hub and puts the picked choice in the field. While the field has a
// choice that it may be left without, the empty key empties the field.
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

// choices returns a pick list of the choices by their titles, with the current choice marked and selected and the selected choice's detail
// in the detail pane. Enter or the button labeled verb passes the selected choice to pick.
func (k *Kit) choices(title string, intro []string, verb string, choices []Choice, current string, pick func(choice Choice) tea.Cmd) *cards.List {
	var rows [][]string
	var look theme.ID
	list := k.choiceList(intro, choices, cards.ListSpec{
		Title: title,
		Key:   "pick:" + title,
		// The choices never change, so the rows are made once for each style and returned as the same slice while that style is in use, and
		// the list reads them as unchanged rows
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

// choiceList returns a list of the choices, each row a mark cell and the choice's title, built like every list of choices in the kit:
// typing filters it from the first key, the selected choice's detail shows in the detail pane, the intro's lines sit above the rows, and
// choices with a group sit under its heading. The spec gives the title, the key, the rows, the buttons and their actions, and the keymap
// contexts beside the hub's row keys.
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

// Picker is a screen's picker for every setting with a value of one kind, registered under the kind that those settings give in their
// Picks.
type Picker struct {
	// Open opens the pick list over the hub
	Open func(kit *Kit, hub *cards.Hub, ask Ask) tea.Cmd
	// Beside returns the setting keys that one choice sets together with the setting at key: one row shows them all, and their own rows are
	// left out. It is nil when each choice sets a single value
	Beside func(key string) []string
	// Shown returns the row's text for the current values. When it is nil or returns nothing, the row shows the settings service's text
	Shown func(ask Ask) string
}

// Ask is a request to a picker.
type Ask struct {
	Title string
	Intro []string
	// Key is the setting's key, and empty when a screen asks for itself
	Key string
	// Values has the current values as YAML, by key: the setting's value and the values of the settings beside it
	Values map[string]string
	// Profile is the profile to list from. An empty Profile lists from the active profile
	Profile string
	// The setting's Picks gives Of after the kind to narrow the picker's list, such as to one provider's models. The picker reads it, and an
	// empty Of lists everything
	Of string
	// Item says that the setting at Key is a list and one item is requested: Values has that item under Key, or no value when the item is
	// new, and Done receives the picked item under Key, while the asker saves the list
	Item bool
	// Verb is the word on the button that picks, such as Add when the pick ends a job. An empty verb shows Choose
	Verb string
	// Done receives the values to save as YAML, by key. A null value restores a default. The asker ends the job once they are saved
	Done func(values map[string]string) tea.Cmd
	// Empty stores the setting's empty value. It is nil when the setting can't be left empty.
	Empty func() tea.Cmd
}

// heldTexts caches the text that each YAML value encodes, by the value, as pickers last read it.
var heldTexts = struct {
	sync.Mutex
	read map[string]heldText
}{}

type heldText struct {
	text string
	ok   bool
}

// heldKept is the number of values that heldTexts caches before it clears them all.
const heldKept = 1024

// Held returns the text that a YAML value encodes, the way a picker reads the value it shows, and false when the value is not text. The
// text is cached, because a row reads its value on every draw.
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

// Mark returns the mark before a choice in a list with a current choice: filled on the current choice, hollow on the others, and nothing
// in a list without a current choice.
func (k *Kit) Mark(marked, on bool) string {
	switch {
	case !marked:
		return ""
	case on:
		return k.Env.Theme.Glyphs.Live
	}
	return render.Dim(k.Env.Theme.Glyphs.Hollow, k.Env.Theme)
}

// Ask asks one question over the hub in a form of one typed field, with the field's help in the form's help pane. Enter or the button
// labeled submit passes the trimmed answer to done. An empty answer is refused.
func (k *Kit) Ask(hub *cards.Hub, title string, field cards.Field, submit string, done func(text string) tea.Cmd) tea.Cmd {
	return k.ask(hub, title, field, submit, true, done, nil)
}

// AskAny is Ask that accepts an empty answer too, for a value that the user clears by leaving its field empty.
func (k *Kit) AskAny(hub *cards.Hub, title string, field cards.Field, submit string, done func(text string) tea.Cmd) tea.Cmd {
	return k.ask(hub, title, field, submit, false, done, nil)
}

// AskOr is Ask that runs left when the form closes without an answer, through the way back or with its hub, for an asker that waits for
// the answer.
func (k *Kit) AskOr(hub *cards.Hub, title string, field cards.Field, submit string, done func(text string) tea.Cmd, left func() tea.Cmd) tea.Cmd {
	return k.ask(hub, title, field, submit, true, done, left)
}

// ask pushes a single-field question form over the hub, and the form refuses an empty answer when one is required.
func (k *Kit) ask(hub *cards.Hub, title string, field cards.Field, submit string, required bool, done func(text string) tea.Cmd, left func() tea.Cmd) tea.Cmd {
	field.ID, field.Required = "answer", required
	// The question is settled once: by its answer, or the first time its form closes, because a dialog that leaves the screen and shows
	// again closes the form more than once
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

// Call runs call off the UI loop, then then with its result on the UI loop. A failure raises its reason as an error toast through the hub.
func Call[R any](hub *cards.Hub, call func() (R, error), then func(result R) tea.Cmd) tea.Cmd {
	return Async(func() func() tea.Cmd {
		result, err := call()
		return func() tea.Cmd {
			if err != nil {
				return hub.Fail(Reason(err))
			}
			return then(result)
		}
	})
}

// Waiting returns the static text that a list shows in place of its rows: a fixed text when they could not be read, cards.Loading while
// they are read, which the list shows beside a spinner until they arrive, and otherwise the screen's own empty text. It never shows the
// error's words: the screen that received the error raises its reason as a toast.
func Waiting(loaded bool, err error, none string) string {
	switch {
	case err != nil:
		return lang.T("Loading failed.")
	case !loaded:
		return cards.Loading
	}
	return none
}

// Reason returns an error's words for the user: a service error's message, or the error's text in the window's language.
func Reason(err error) string {
	if failure, ok := errors.AsType[*connect.Error](err); ok {
		return failure.Message()
	}
	return lang.Error(err)
}
