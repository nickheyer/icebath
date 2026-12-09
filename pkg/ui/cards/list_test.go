package cards

import (
	"slices"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// byOf returns each button's second action, in the buttons' order.
func byOf(hints []wm.Hint) []string {
	out := make([]string, len(hints))
	for i, h := range hints {
		out[i] = h.By
	}
	return out
}

func TestAPickListsAcceptActionRunsTheButtonThatNamesIt(t *testing.T) {
	km := keys.Default()
	RegisterHubKeys(km)
	var ran []string
	run := func(id string) func(*List, int) tea.Cmd {
		return func(*List, int) tea.Cmd { ran = append(ran, id); return nil }
	}
	rows := [][]string{{"one"}}
	list := func(pick bool, hints func(*List, int) []wm.Hint) *List {
		l := NewList(&Env{Keys: km}, ListSpec{Context: HubContext, Primary: "hub.use", Pick: pick, Columns: []render.Column{{}},
			Rows:    func() [][]string { return rows },
			Free:    map[string]bool{"hub.add": true},
			Hints:   hints,
			Actions: map[string]func(*List, int) tea.Cmd{"hub.use": run("hub.use"), "hub.add": run("hub.add"), "hub.remove": run("hub.remove")}})
		l.Refresh()
		if l.Index() != 0 {
			t.Fatalf("the cursor is on row %d, want the list's one row", l.Index())
		}
		return l
	}
	accept := func(l *List) []string {
		ran = nil
		l.Update(wm.ActionMsg{ID: pickAccept})
		return ran
	}
	own := func(hints ...wm.Hint) func(*List, int) []wm.Hint {
		return func(*List, int) []wm.Hint { return hints }
	}

	// The accept action runs the first of a pick list's own buttons, regardless of that button's action
	l := list(true, own(wm.Hint{Action: "hub.add"}, wm.Hint{Action: "hub.remove"}))
	if got := byOf(l.Hints()); !slices.Equal(got, []string{pickAccept, ""}) {
		t.Errorf("the buttons have the second actions %q, want the accept action on the first button", got)
	}
	if got := accept(l); !slices.Equal(got, []string{"hub.add"}) {
		t.Errorf("the accept action ran %v, want the first button's action", got)
	}

	// A first button that is only a word has no action to run, so no button gets the accept action as its second action and the accept
	// action runs nothing
	l = list(true, own(wm.Hint{Label: "locked"}, wm.Hint{Action: "hub.remove"}))
	if got := byOf(l.Hints()); !slices.Equal(got, []string{"", ""}) {
		t.Errorf("the buttons after a word have the second actions %q, want every second action empty", got)
	}
	if got := accept(l); len(got) != 0 {
		t.Errorf("the accept action ran %v on a row whose first button is only a word", got)
	}

	// A pick list without its own buttons runs its primary action, wherever that action's button sits among the context's actions
	l = list(true, nil)
	hints := l.Hints()
	at := slices.IndexFunc(hints, func(h wm.Hint) bool { return h.Action == "hub.use" })
	if at < 0 || hints[at].By != pickAccept || len(slices.DeleteFunc(byOf(hints), func(by string) bool { return by == "" })) != 1 {
		t.Errorf("the buttons %v have the second actions %q, want the accept action only on the primary action's button", hints, byOf(hints))
	}
	if got := accept(l); !slices.Equal(got, []string{"hub.use"}) {
		t.Errorf("the accept action ran %v, want the primary action", got)
	}

	// In a list that is not a pick list, the accept action only closes the search bar, so no button gets the accept action as its second
	// action
	l = list(false, own(wm.Hint{Action: "hub.add"}))
	if got := byOf(l.Hints()); !slices.Equal(got, []string{""}) {
		t.Errorf("the buttons in a list that is not a pick list have the second actions %q, want every second action empty", got)
	}
	if got := accept(l); len(got) != 0 {
		t.Errorf("the accept action ran %v in a list that is not a pick list", got)
	}

	// While a key is being recorded, the buttons are the recording buttons, and the accept action presses none of them
	l = list(true, own(wm.Hint{Action: "hub.add"}))
	l.Capture("Press a key.", func(string) tea.Cmd { return nil })
	if got := l.Hints(); len(got) != 1 || got[0].Action != "capture.cancel" || got[0].By != "" {
		t.Errorf("the buttons while a key is recorded are %v, want the way out alone", got)
	}
}
