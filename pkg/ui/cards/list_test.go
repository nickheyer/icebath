package cards

import (
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// byOf extracts each hint's secondary action ID.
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
			t.Fatalf("cursor index = %d, want 0", l.Index())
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

	// Accept runs the first hint button regardless of its action ID.
	l := list(true, own(wm.Hint{Action: "hub.add"}, wm.Hint{Action: "hub.remove"}))
	if got := byOf(l.Hints()); !slices.Equal(got, []string{pickAccept, ""}) {
		t.Errorf("hint By actions = %q, want [%q, \"\"]", got, pickAccept)
	}
	if got := accept(l); !slices.Equal(got, []string{"hub.add"}) {
		t.Errorf("accept ran %v, want [hub.add]", got)
	}

	// A label-only first button has no action, so pickAccept is unassigned and ignored.
	l = list(true, own(wm.Hint{Label: "locked"}, wm.Hint{Action: "hub.remove"}))
	if got := byOf(l.Hints()); !slices.Equal(got, []string{"", ""}) {
		t.Errorf("hint By actions = %q, want empty", got)
	}
	if got := accept(l); len(got) != 0 {
		t.Errorf("accept ran %v on label-only first button, want none", got)
	}

	// Without custom Hints, a pick list assigns pickAccept to its primary action button.
	l = list(true, nil)
	hints := l.Hints()
	at := slices.IndexFunc(hints, func(h wm.Hint) bool { return h.Action == "hub.use" })
	if at < 0 || hints[at].By != pickAccept || len(slices.DeleteFunc(byOf(hints), func(by string) bool { return by == "" })) != 1 {
		t.Errorf("hints = %v, By = %q, want pickAccept only on hub.use", hints, byOf(hints))
	}
	if got := accept(l); !slices.Equal(got, []string{"hub.use"}) {
		t.Errorf("accept ran %v, want [hub.use]", got)
	}

	// Non-pick lists only close the search bar on search.accept, leaving hints unchanged.
	l = list(false, own(wm.Hint{Action: "hub.add"}))
	if got := byOf(l.Hints()); !slices.Equal(got, []string{""}) {
		t.Errorf("non-pick hint By actions = %q, want empty", got)
	}
	if got := accept(l); len(got) != 0 {
		t.Errorf("non-pick accept ran %v, want none", got)
	}

	// During key capture, only the capture cancel hint is shown.
	l = list(true, own(wm.Hint{Action: "hub.add"}))
	l.Capture("Press a key.", func(string) tea.Cmd { return nil })
	if got := l.Hints(); len(got) != 1 || got[0].Action != "capture.cancel" || got[0].By != "" {
		t.Errorf("capture hints = %v, want [capture.cancel]", got)
	}
}

func TestHubFailRendersInlineErrorAndClearsOnInput(t *testing.T) {
	km := keys.Default()
	RegisterHubKeys(km)
	env := &Env{Theme: theme.Plain(), Keys: km}
	l := NewList(env, ListSpec{
		Title:   "Sessions",
		Context: HubContext,
		Primary: "hub.use",
		Pick:    true,
		Columns: []render.Column{{}},
		Rows:    func() [][]string { return [][]string{{"row"}} },
	})
	l.Refresh()
	hub := NewHub(env, "sessions", l, func() (int, int) { return 80, 20 })

	// Hub.Fail displays the error inline in the footer without starting a busy spinner.
	if cmd := hub.Fail("Could not delete session."); cmd == nil {
		t.Fatal("Hub.Fail returned nil command, want notification command")
	}
	if hub.Waiting() {
		t.Fatal("Hub.Waiting() = true after Fail, want false")
	}
	if view := ansi.Strip(hub.View(80, 12)); !strings.Contains(view, "Could not delete session.") {
		t.Fatalf("Hub.View after Fail missing inline error:\n%s", view)
	}

	// User interaction clears the displayed inline error.
	hub.Update(wm.ActionMsg{ID: "list.down"})
	if view := ansi.Strip(hub.View(80, 12)); strings.Contains(view, "Could not delete session.") {
		t.Fatalf("Hub.View still shows inline error after user action:\n%s", view)
	}

	// Transitioning from Fail to Busy to Quiet updates the cached footer lines cleanly.
	hub.Fail("First error.")
	_ = hub.View(80, 12)
	hub.Busy("Working...")
	if view := ansi.Strip(hub.View(80, 12)); !strings.Contains(view, "Working...") || strings.Contains(view, "First error.") {
		t.Fatalf("Hub.View after Busy = \n%s", view)
	}
	hub.Quiet()
	if view := ansi.Strip(hub.View(80, 12)); strings.Contains(view, "Working...") || strings.Contains(view, "First error.") {
		t.Fatalf("Hub.View after Quiet still contains footer note:\n%s", view)
	}
}
