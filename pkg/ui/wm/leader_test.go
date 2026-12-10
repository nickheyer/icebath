package wm

import (
	"slices"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
)

// heard is a test card that records every message it receives.
type heard struct{ got []tea.Msg }

func (c *heard) Title() string                      { return "heard" }
func (c *heard) Init() tea.Cmd                      { return nil }
func (c *heard) Update(msg tea.Msg) (Card, tea.Cmd) { c.got = append(c.got, msg); return c, nil }
func (c *heard) View(int, int) string               { return "" }

// TestTheLeaderKey verifies leader sequences, literal pass-through, cancel keys, click dismissal, and timeout behavior.
func TestTheLeaderKey(t *testing.T) {
	bound := keys.Default()
	for id, want := range map[string]string{"leader.window.focus.left": "ctrl+x h", "leader.literal": "ctrl+x ctrl+x",
		"leader.palette": "ctrl+x space", "leader.window.move.left": "ctrl+x H"} {
		if got := bound.Sequence(id); got != want {
			t.Errorf("%s sequence = %q, want %q", id, got, want)
		}
	}
	if got := bound.Sequences("leader.window.focus.left"); got != "ctrl+x h, ctrl+x left" {
		t.Errorf("focus left sequences = %q, want %q", got, "ctrl+x h, ctrl+x left")
	}
	if second := bound.After(keys.Press("ctrl+x")); !second.Again {
		t.Errorf("double leader returned %+v, want Again=true", second)
	}
	for _, chord := range []string{"esc", "ctrl+g"} {
		if second := bound.After(keys.Press(chord)); !second.Cancel {
			t.Errorf("%s after leader returned %+v, want Cancel=true", chord, second)
		}
	}
	for chord, want := range map[string]string{"h": "window.focus.left", "H": "window.move.left", "z": "window.zoom", "space": "palette",
		":": "palette", "5": "workspace.5", "shift+tab": "tabs.cycle.back"} {
		if second := bound.After(keys.Press(chord)); !slices.Equal(second.Targets, []string{want}) {
			t.Errorf("%s after leader returned %+v, want target %s", chord, second, want)
		}
	}
	if second := bound.After(keys.Press("y")); !second.Unknown() {
		t.Errorf("y after leader returned %+v, want Unknown=true", second)
	}
	// Typing keys cannot be the leader, and the leader key itself cannot follow it.
	for _, chord := range []string{"a", "space", "enter"} {
		if err := keys.Default().Set(keys.LeaderID, []string{chord}); err == nil {
			t.Errorf("%s unexpectedly accepted as leader", chord)
		}
	}
	if err := bound.Set("leader.window.zoom", []string{"ctrl+x"}); err == nil {
		t.Error("leader key unexpectedly accepted as follow-up")
	}
	if err := bound.Set("leader.literal", []string{"p"}); err == nil {
		t.Error("leader.literal unexpectedly accepted a custom key")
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
		t.Fatalf("double leader Leading() = %v, sent %v; want false and 1 message", m.Leading(), card.got)
	}
	if k, ok := card.got[0].(tea.KeyPressMsg); !ok || k.String() != "ctrl+x" {
		t.Errorf("double leader sent %v, want KeyPressMsg ctrl+x", card.got[0])
	}
	card.got = nil
	for _, chord := range []string{"y", "esc"} {
		press("ctrl+x")
		press(chord)
		if m.Leading() || len(card.got) != 0 {
			t.Errorf("%s after leader Leading() = %v, sent %v; want false and empty", chord, m.Leading(), card.got)
		}
	}
	press("ctrl+x")
	press("z")
	if m.Leading() || m.Active().zoom == nil {
		t.Errorf("z after leader Leading() = %v, zoomed = %v; want false and true", m.Leading(), m.Active().zoom != nil)
	}
	// A click closes leader mode.
	press("ctrl+x")
	m.Update(tea.MouseClickMsg{X: 50, Y: 15, Button: tea.MouseLeft})
	if m.Leading() {
		t.Error("mouse click left leader mode active")
	}
	// Timeout closes leader mode only for the matching leader generation.
	m.SetLeaderWait(time.Second)
	press("ctrl+x")
	m.Update(leaderTickMsg{n: m.leader.n - 1})
	if !m.Leading() {
		t.Error("stale leader tick closed newer leader mode")
	}
	m.Update(leaderTickMsg{n: m.leader.n})
	if m.Leading() {
		t.Error("expired leader tick did not close leader mode")
	}
	m.SetLeaderWait(-time.Second)
	if m.LeaderWait() != 0 {
		t.Errorf("negative LeaderWait clamped to %s, want 0", m.LeaderWait())
	}
}
