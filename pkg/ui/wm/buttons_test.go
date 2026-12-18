package wm

import (
	"slices"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
)

// buttoned is a test card that records fired actions and key presses.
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

// chordsOf extracts the legend key string from each buttonKey.
func chordsOf(keyed []buttonKey) []string {
	out := make([]string, len(keyed))
	for i, k := range keyed {
		out[i] = k.chord
	}
	return out
}

// rest advances frames until the layout settles for 3 consecutive frames.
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
		t.Fatal("window manager did not settle")
	}
}

func TestADialogsButtonsTakeEnterEscYNAndNumbers(t *testing.T) {
	m := stage(t, 120, 40)
	card := &buttoned{hints: []Hint{{Action: "test.open", Label: "open"}, {Action: "test.add", Label: "add"},
		{Action: "palette", Label: "commands"}, {Action: "test.row", Label: "row", Key: "7"}, {Label: "a note"},
		{Action: "confirm.yes", Label: "yes"}, {Action: "palette.close", Label: "close"}}}
	m.ShowOverlay(card)
	m.rest(t)
	// First button takes enter, close takes esc, confirm.yes takes y, and explicit/numbered buttons keep digits; hints without an action get no key.
	want := []string{"enter", "1", "2", "7", "", "y", "esc"}
	if got := chordsOf(m.buttonKeys(m.overlay, card.hints)); !slices.Equal(got, want) {
		t.Fatalf("dialog button keys = %q, want %q", got, want)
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
		t.Errorf("unbound digit fired %v, typed %v; want no actions and ['5']", card.fired, card.typed)
	}

	// While typing is active, digits and unbound 'y' pass through as text instead of triggering buttons.
	card.typing = true
	m.rest(t)
	want = []string{"enter", "", "", "", "", "", "esc"}
	if got := chordsOf(m.buttonKeys(m.overlay, card.hints)); !slices.Equal(got, want) {
		t.Fatalf("typing dialog button keys = %q, want %q", got, want)
	}
	card.fired, card.typed = nil, nil
	m.Update(keys.Press("1"))
	if len(card.fired) != 0 || !slices.Equal(card.typed, []string{"1"}) {
		t.Errorf("digit during text input fired %v, typed %v; want no actions and ['1']", card.fired, card.typed)
	}
}

func TestAWindowsButtonShowsItsActionsOwnKey(t *testing.T) {
	m := stage(t, 120, 40)
	card := &buttoned{hints: []Hint{{Action: "palette", Label: "commands"}, {Action: "test.add", Label: "add"}}}
	m.Open(m.Active(), card)
	m.rest(t)
	e := m.focused()
	if e == nil || e.card != card {
		t.Fatal("expected window to be focused")
	}
	// Stage windows show direct keybindings (not leader sequences); the first button takes enter unless overridden.
	want := []string{"enter", "1"}
	if got := chordsOf(m.buttonKeys(e, card.hints)); !slices.Equal(got, want) {
		t.Fatalf("window button keys = %q, want %q", got, want)
	}
	card.hints = []Hint{{Action: "test.open", Label: "open"}, {Action: "palette", Label: "commands"}, {Action: "notify.tray", Label: "notifications"}}
	want = []string{"enter", m.keys.Display("palette"), "1"}
	if got := chordsOf(m.buttonKeys(e, card.hints)); !slices.Equal(got, want) {
		t.Fatalf("window button keys = %q, want %q", got, want)
	}
}

// pressing sends chord to the manager and returns the actions fired at card.
func pressing(m *Model, card *buttoned, chord string) []string {
	card.fired = nil
	m.Update(keys.Press(chord))
	return card.fired
}

func TestAButtonShowsTheKeyOfItsSecondAction(t *testing.T) {
	m := stage(t, 120, 40)
	// First button binds its secondary action (search.accept).
	card := &buttoned{contexts: []string{keys.Search}, hints: []Hint{{Action: "test.add", Label: "add", By: "search.accept"},
		{Action: "test.open", Label: "open"}}}
	m.ShowOverlay(card)
	m.rest(t)
	want := []string{m.keys.Pressed("search.accept"), "1"}
	if got := chordsOf(m.buttonKeys(m.overlay, card.hints)); want[0] != "enter" || !slices.Equal(got, want) {
		t.Fatalf("button keys = %q, want %q", got, want)
	}
	if got := pressing(m, card, "enter"); !slices.Equal(got, []string{"search.accept"}) {
		t.Errorf("enter fired %v, want [search.accept]", got)
	}

	// Rebinding search.accept frees enter for the first button's primary action.
	if err := m.keys.Rebind("search.accept", "ctrl+j"); err != nil {
		t.Fatal(err)
	}
	m.rest(t)
	if got := chordsOf(m.buttonKeys(m.overlay, card.hints)); !slices.Equal(got, []string{"enter", "1"}) {
		t.Fatalf("after rebinding search.accept, button keys = %q, want [enter 1]", got)
	}
	if got := pressing(m, card, "enter"); !slices.Equal(got, []string{"test.add"}) {
		t.Errorf("enter fired %v, want [test.add]", got)
	}
}

func TestAButtonsSecondActionGivesWayToTheActionThatHasTheKey(t *testing.T) {
	m := stage(t, 120, 40)
	// Enter dispatches edit.apply ahead of search.accept, so edit.apply claims enter.
	card := &buttoned{contexts: []string{keys.Edit, keys.Search}, hints: []Hint{{Action: "test.add", Label: "add", By: "search.accept"},
		{Action: "edit.apply"}}}
	m.ShowOverlay(card)
	m.rest(t)
	want := []string{"1", "enter"}
	if got := chordsOf(m.buttonKeys(m.overlay, card.hints)); !slices.Equal(got, want) {
		t.Fatalf("button keys = %q, want %q", got, want)
	}
	if got := pressing(m, card, "enter"); !slices.Equal(got, []string{"edit.apply"}) {
		t.Errorf("enter fired %v, want [edit.apply]", got)
	}
}

func TestAButtonShowsNoKeyThatDoesSomethingElseNow(t *testing.T) {
	m := stage(t, 120, 40)
	// Search context claims enter and esc, so other buttons fall back to digits.
	card := &buttoned{contexts: []string{keys.Search}, hints: []Hint{{Action: "edit.apply", Label: "save"},
		{Action: "palette.close", Label: "close"}}}
	m.ShowOverlay(card)
	m.rest(t)
	want := []string{"1", "2"}
	if got := chordsOf(m.buttonKeys(m.overlay, card.hints)); !slices.Equal(got, want) {
		t.Fatalf("button keys = %q, want %q", got, want)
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
		t.Fatal("expected window to be focused")
	}
	// Unbound letter keys pass through as text while typing.
	want := []string{"enter", ""}
	if got := chordsOf(m.buttonKeys(e, card.hints)); !slices.Equal(got, want) {
		t.Fatalf("typing window button keys = %q, want %q", got, want)
	}
	// Adding keys.View binds both view.copy and enter within that context.
	card.contexts = []string{keys.View}
	want = []string{"", m.keys.Pressed("view.copy")}
	if got := chordsOf(m.buttonKeys(e, card.hints)); want[1] == "" || !slices.Equal(got, want) {
		t.Fatalf("with View context active, button keys = %q, want %q", got, want)
	}
	if got := pressing(m, card, want[1]); !slices.Equal(got, []string{"view.copy"}) {
		t.Errorf("%s fired %v, want view.copy", want[1], got)
	}
}

func TestATypingDialogShowsCardLocalBoundButtonKeys(t *testing.T) {
	m := stage(t, 120, 40)
	const ctxName = "test.pick"
	if keys.ContextDoc(ctxName) == "" {
		if err := keys.AddContext(ctxName, "test pick list"); err != nil {
			t.Fatal(err)
		}
	}
	m.keys.Register(keys.Action{ID: "test.pick.delete", Context: ctxName, Label: "delete", Default: []string{"ctrl+d", "delete"}})
	m.keys.Register(keys.Action{ID: "test.pick.more", Context: ctxName, Label: "more", Default: []string{"ctrl+o"}})
	card := &buttoned{
		typing:   true,
		contexts: []string{ctxName, keys.Search, keys.Text},
		hints: []Hint{
			{Action: "test.open", Label: "open", By: "search.accept"},
			{Action: "test.pick.delete"},
			{Action: "palette", Label: "commands"},
			{Action: "test.pick.more"},
		},
	}
	m.ShowOverlay(card)
	m.rest(t)
	want := []string{"enter", m.keys.Display("test.pick.delete"), "", m.keys.Display("test.pick.more")}
	if got := chordsOf(m.buttonKeys(m.overlay, card.hints)); !slices.Equal(got, want) {
		t.Fatalf("typing dialog button keys = %q, want %q", got, want)
	}
	if got := pressing(m, card, "ctrl+d"); !slices.Equal(got, []string{"test.pick.delete"}) {
		t.Errorf("ctrl+d fired %v, want [test.pick.delete]", got)
	}
	if got := pressing(m, card, "delete"); !slices.Equal(got, []string{"test.pick.delete"}) {
		t.Errorf("delete fired %v, want [test.pick.delete]", got)
	}
}
