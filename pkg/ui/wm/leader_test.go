package wm

import (
	"slices"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
)

// heard is a card that keeps every message it receives
type heard struct{ got []tea.Msg }

func (c *heard) Title() string                      { return "heard" }
func (c *heard) Init() tea.Cmd                      { return nil }
func (c *heard) Update(msg tea.Msg) (Card, tea.Cmd) { c.got = append(c.got, msg); return c, nil }
func (c *heard) View(int, int) string               { return "" }

// alpha's leader: ctrl+x and then a key, the keys after it spelled after the leader, the leader pressed twice reaching the window as itself,
// esc and ctrl+g closing the keys, a key after the leader firing what it names, an unknown key closing them with nothing done, and the wait
// that closes them automatically
func TestTheLeaderKey(t *testing.T) {
	bound := keys.Default()
	for id, want := range map[string]string{"leader.window.focus.left": "ctrl+x h", "leader.literal": "ctrl+x ctrl+x",
		"leader.palette": "ctrl+x space", "leader.window.move.left": "ctrl+x H"} {
		if got := bound.Sequence(id); got != want {
			t.Errorf("%s is spelled %q, want %q", id, got, want)
		}
	}
	if got := bound.Sequences("leader.window.focus.left"); got != "ctrl+x h, ctrl+x left" {
		t.Errorf("the keys of focus left are spelled %q", got)
	}
	if second := bound.After(keys.Press("ctrl+x")); !second.Again {
		t.Errorf("the leader pressed twice asks for %+v", second)
	}
	for _, chord := range []string{"esc", "ctrl+g"} {
		if second := bound.After(keys.Press(chord)); !second.Cancel {
			t.Errorf("%s after the leader asks for %+v", chord, second)
		}
	}
	for chord, want := range map[string]string{"h": "window.focus.left", "H": "window.move.left", "z": "window.zoom", "space": "palette",
		":": "palette", "5": "workspace.5", "shift+tab": "tabs.cycle.back"} {
		if second := bound.After(keys.Press(chord)); !slices.Equal(second.Targets, []string{want}) {
			t.Errorf("%s after the leader asks for %+v, want %s", chord, second, want)
		}
	}
	if second := bound.After(keys.Press("y")); !second.Unknown() {
		t.Errorf("y after the leader asks for %+v", second)
	}
	// A key that types text can't lead, and the leader's own key can't follow it
	for _, chord := range []string{"a", "space", "enter"} {
		if err := keys.Default().Set(keys.LeaderID, []string{chord}); err == nil {
			t.Errorf("%s was taken as the leader", chord)
		}
	}
	if err := bound.Set("leader.window.zoom", []string{"ctrl+x"}); err == nil {
		t.Error("the leader's own key was taken after it")
	}
	if err := bound.Set("leader.literal", []string{"p"}); err == nil {
		t.Error("the leader pressed twice took a separate key")
	}

	m := New()
	m.SetSize(100, 30)
	card := &heard{}
	m.AddWorkspace("1", card)
	press := func(chord string) { m.Update(keys.Press(chord)) }
	card.got = nil
	press("ctrl+x")
	if !m.Leading() {
		t.Fatal("ctrl+x did not lead")
	}
	press("ctrl+x")
	if m.Leading() || len(card.got) != 1 {
		t.Fatalf("the leader pressed twice left the keys waiting (%v) and sent the window %v", m.Leading(), card.got)
	}
	if k, ok := card.got[0].(tea.KeyPressMsg); !ok || k.String() != "ctrl+x" {
		t.Errorf("the leader pressed twice sent the window %v", card.got[0])
	}
	card.got = nil
	for _, chord := range []string{"y", "esc"} {
		press("ctrl+x")
		press(chord)
		if m.Leading() || len(card.got) != 0 {
			t.Errorf("%s after the leader left the keys waiting (%v) and sent the window %v", chord, m.Leading(), card.got)
		}
	}
	press("ctrl+x")
	press("z")
	if m.Leading() || m.Active().zoom == nil {
		t.Errorf("z after the leader left the keys waiting (%v) and the window zoomed %v", m.Leading(), m.Active().zoom != nil)
	}
	// A click closes the keys after the leader
	press("ctrl+x")
	m.Update(tea.MouseClickMsg{X: 50, Y: 15, Button: tea.MouseLeft})
	if m.Leading() {
		t.Error("a click left the keys after the leader waiting")
	}
	// The wait closes them once it runs out. The wait for an earlier leader leaves a later leader waiting
	m.SetLeaderWait(time.Second)
	press("ctrl+x")
	m.Update(leaderTickMsg{n: m.leader.n - 1})
	if !m.Leading() {
		t.Error("the wait for an earlier leader closed the keys after a later leader")
	}
	m.Update(leaderTickMsg{n: m.leader.n})
	if m.Leading() {
		t.Error("the wait ran out and the keys after the leader still wait")
	}
	m.SetLeaderWait(-time.Second)
	if m.LeaderWait() != 0 {
		t.Errorf("a wait below zero is kept as %s", m.LeaderWait())
	}
}
