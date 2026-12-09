package wm

import (
	"slices"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
)

// buttoned is a card with buttons that keeps the actions fired at it and the keys it was sent as typed.
type buttoned struct {
	hints    []Hint
	contexts []string
	typing   bool
	fired    []string
	typed    []string
}

func (c *buttoned) Title() string { return "buttoned" }
func (c *buttoned) Init() tea.Cmd { return nil }
func (c *buttoned) Update(msg tea.Msg) (Card, tea.Cmd) {
	switch msg := msg.(type) {
	case ActionMsg:
		c.fired = append(c.fired, msg.ID)
	case tea.KeyPressMsg:
		c.typed = append(c.typed, msg.String())
	}
	return c, nil
}
func (c *buttoned) View(int, int) string { return "a few words" }
func (c *buttoned) Hints() []Hint        { return c.hints }
func (c *buttoned) Contexts() []string   { return c.contexts }
func (c *buttoned) Typing() bool         { return c.typing }
func (c *buttoned) MinSize() (int, int)  { return 90, 8 }

// chordsOf returns each button key in the form that the button legend shows.
func chordsOf(keyed []buttonKey) []string {
	out := make([]string, len(keyed))
	for i, k := range keyed {
		out[i] = k.chord
	}
	return out
}

// rest steps the frames until the screen has been still for a few of them, drawing each.
func (m *Model) rest(t *testing.T) {
	t.Helper()
	still := 0
	for frames := 0; frames < 600 && still < 3; frames++ {
		if m.Advance(1.0 / 60) {
			still = 0
		} else {
			still++
		}
		m.owed = true
		m.View()
	}
	if still < 3 {
		t.Fatal("the window manager never came to rest")
	}
}

func TestADialogsButtonsTakeEnterEscYNAndNumbers(t *testing.T) {
	m := stage(t, 120, 40)
	card := &buttoned{hints: []Hint{{Action: "test.open", Label: "open"}, {Action: "test.add", Label: "add"},
		{Action: "palette", Label: "commands"}, {Action: "test.row", Label: "row", Key: "7"}, {Label: "a note"},
		{Action: "confirm.yes", Label: "yes"}, {Action: "palette.close", Label: "close"}}}
	m.ShowOverlay(card)
	m.rest(t)
	// The first button takes enter, the way out takes esc and a yes button takes y. A command with its own key shows a number on a dialog,
	// like every remaining button, and a button keeps the number that its card gave it. A hint without an action is not a button and does
	// not take a key
	want := []string{"enter", "1", "2", "7", "", "y", "esc"}
	if got := chordsOf(m.buttonKeys(m.overlay, card.hints)); !slices.Equal(got, want) {
		t.Fatalf("the dialog's buttons take the keys %q, want %q", got, want)
	}
	for chord, action := range map[string]string{"1": "test.add", "7": "test.row"} {
		card.fired = nil
		m.Update(keys.Press(chord))
		if !slices.Equal(card.fired, []string{action}) {
			t.Errorf("%s fired %v, want %s", chord, card.fired, action)
		}
	}
	card.fired, card.typed = nil, nil
	m.Update(keys.Press("5"))
	if len(card.fired) != 0 || !slices.Equal(card.typed, []string{"5"}) {
		t.Errorf("a number no button shows fired %v and was typed as %v", card.fired, card.typed)
	}

	// While the card takes text, a number types into it, so no button shows a number. The card has no context that binds y, so y types too
	card.typing = true
	m.rest(t)
	want = []string{"enter", "", "", "", "", "", "esc"}
	if got := chordsOf(m.buttonKeys(m.overlay, card.hints)); !slices.Equal(got, want) {
		t.Fatalf("while the dialog takes text, the buttons take the keys %q, want %q", got, want)
	}
	card.fired, card.typed = nil, nil
	m.Update(keys.Press("1"))
	if len(card.fired) != 0 || !slices.Equal(card.typed, []string{"1"}) {
		t.Errorf("a number typed into a dialog's text fired %v and was typed as %v", card.fired, card.typed)
	}
}

func TestAWindowsButtonShowsItsActionsOwnKey(t *testing.T) {
	m := stage(t, 120, 40)
	card := &buttoned{hints: []Hint{{Action: "palette", Label: "commands"}, {Action: "test.add", Label: "add"}}}
	m.Open(m.Active(), card)
	m.rest(t)
	e := m.focused()
	if e == nil || e.card != card {
		t.Fatal("the window does not have the focus")
	}
	// The palette's direct key shows on a stage window, and a key after the leader never does. The first button takes enter only when its
	// action has none of the four keys
	want := []string{"enter", "1"}
	if got := chordsOf(m.buttonKeys(e, card.hints)); !slices.Equal(got, want) {
		t.Fatalf("the window's buttons take the keys %q, want %q", got, want)
	}
	card.hints = []Hint{{Action: "test.open", Label: "open"}, {Action: "palette", Label: "commands"}, {Action: "notify.tray", Label: "notifications"}}
	want = []string{"enter", m.keys.Display("palette"), "1"}
	if got := chordsOf(m.buttonKeys(e, card.hints)); !slices.Equal(got, want) {
		t.Fatalf("the window's buttons take the keys %q, want %q", got, want)
	}
}

// pressing sends the key to the manager and returns the actions that it fired at the card.
func pressing(m *Model, card *buttoned, chord string) []string {
	card.fired = nil
	m.Update(keys.Press(chord))
	return card.fired
}

func TestAButtonShowsTheKeyOfItsSecondAction(t *testing.T) {
	m := stage(t, 120, 40)
	// The card runs its first button on the search bar accept action, like a pick list
	card := &buttoned{contexts: []string{keys.Search}, hints: []Hint{{Action: "test.add", Label: "add", By: "search.accept"},
		{Action: "test.open", Label: "open"}}}
	m.ShowOverlay(card)
	m.rest(t)
	want := []string{m.keys.Pressed("search.accept"), "1"}
	if got := chordsOf(m.buttonKeys(m.overlay, card.hints)); want[0] != "enter" || !slices.Equal(got, want) {
		t.Fatalf("the buttons take the keys %q, want %q", got, want)
	}
	if got := pressing(m, card, "enter"); !slices.Equal(got, []string{"search.accept"}) {
		t.Errorf("enter fired %v, want the second action for the button that shows enter", got)
	}

	// The key follows the keymap: once the second action has another key, enter is free and the first button takes enter like any other
	// first button
	if err := m.keys.Rebind("search.accept", "ctrl+j"); err != nil {
		t.Fatal(err)
	}
	m.rest(t)
	if got := chordsOf(m.buttonKeys(m.overlay, card.hints)); !slices.Equal(got, []string{"enter", "1"}) {
		t.Fatalf("after the second action moved to another key the buttons take the keys %q", got)
	}
	if got := pressing(m, card, "enter"); !slices.Equal(got, []string{"test.add"}) {
		t.Errorf("enter fired %v, want the first button's action", got)
	}
}

func TestAButtonsSecondActionGivesWayToTheActionThatHasTheKey(t *testing.T) {
	m := stage(t, 120, 40)
	// Enter fires the cell apply action ahead of the search bar action, so the apply button shows enter and the first button does not
	card := &buttoned{contexts: []string{keys.Edit, keys.Search}, hints: []Hint{{Action: "test.add", Label: "add", By: "search.accept"},
		{Action: "edit.apply"}}}
	m.ShowOverlay(card)
	m.rest(t)
	want := []string{"1", "enter"}
	if got := chordsOf(m.buttonKeys(m.overlay, card.hints)); !slices.Equal(got, want) {
		t.Fatalf("the buttons take the keys %q, want %q", got, want)
	}
	if got := pressing(m, card, "enter"); !slices.Equal(got, []string{"edit.apply"}) {
		t.Errorf("enter fired %v, want the action for the button that shows enter", got)
	}
}

func TestAButtonShowsNoKeyThatDoesSomethingElseNow(t *testing.T) {
	m := stage(t, 120, 40)
	// The card search bar has enter and esc, like an open list filter, so neither key shows on a button with another action
	card := &buttoned{contexts: []string{keys.Search}, hints: []Hint{{Action: "edit.apply", Label: "save"},
		{Action: "palette.close", Label: "close"}}}
	m.ShowOverlay(card)
	m.rest(t)
	want := []string{"1", "2"}
	if got := chordsOf(m.buttonKeys(m.overlay, card.hints)); !slices.Equal(got, want) {
		t.Fatalf("the buttons take the keys %q, want %q", got, want)
	}
	for chord, action := range map[string]string{"enter": "search.accept", "esc": "search.close"} {
		if got := pressing(m, card, chord); !slices.Equal(got, []string{action}) {
			t.Errorf("%s fired %v, want %s", chord, got, action)
		}
	}
}

func TestAButtonShowsNoKeyThatTypes(t *testing.T) {
	m := stage(t, 120, 40)
	card := &buttoned{typing: true, hints: []Hint{{Action: "test.open", Label: "open"}, {Action: "view.copy"}}}
	m.Open(m.Active(), card)
	m.rest(t)
	e := m.focused()
	if e == nil || e.card != card {
		t.Fatal("the window does not have the focus")
	}
	// The copy action key is a letter, which types into the card text while no card context binds the letter
	want := []string{"enter", ""}
	if got := chordsOf(m.buttonKeys(e, card.hints)); !slices.Equal(got, want) {
		t.Fatalf("while the window takes text, the buttons take the keys %q, want %q", got, want)
	}
	// With the action's context in force, the letter fires the action and shows on its button. Enter belongs to that context too
	card.contexts = []string{keys.View}
	want = []string{"", m.keys.Pressed("view.copy")}
	if got := chordsOf(m.buttonKeys(e, card.hints)); want[1] == "" || !slices.Equal(got, want) {
		t.Fatalf("with the action context active, the window buttons take the keys %q, want %q", got, want)
	}
	if got := pressing(m, card, want[1]); !slices.Equal(got, []string{"view.copy"}) {
		t.Errorf("%s fired %v, want view.copy", want[1], got)
	}
}
