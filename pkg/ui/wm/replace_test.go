package wm

import (
	"testing"

	tea "charm.land/bubbletea/v2"
)

// named is a test card with a title that records received messages.
type named struct {
	heard
	title string
}

func (c *named) Title() string { return c.title }

func (c *named) Update(msg tea.Msg) (Card, tea.Cmd) {
	c.got = append(c.got, msg)
	return c, nil
}

// swapping is a test card that replaces itself via Model.Replace when sent swapMsg.
type swapping struct {
	named
	model *Model
	next  Card
}

type swapMsg struct{}

func (c *swapping) Update(msg tea.Msg) (Card, tea.Cmd) {
	if _, swap := msg.(swapMsg); swap {
		return c, c.model.Replace(c, c.next)
	}
	c.got = append(c.got, msg)
	return c, nil
}

// TestACardReplacesItselfInItsWindow verifies Model.Replace swaps cards in place, sends ClosedMsg to old, and focuses next.
func TestACardReplacesItselfInItsWindow(t *testing.T) {
	m := stage(t, 80, 30)
	next := &named{title: "next"}
	old := &swapping{named: named{title: "old"}, model: m, next: next}
	m.Open(m.Active(), old)
	e := m.entryOf(old)
	if e == nil {
		t.Fatal("card was not opened")
	}
	m.send(e, swapMsg{})
	if e.card != Card(next) {
		t.Fatalf("window card = %T, want next", e.card)
	}
	closed, focused := false, false
	for _, msg := range old.got {
		if _, ok := msg.(ClosedMsg); ok {
			closed = true
		}
	}
	for _, msg := range next.got {
		if focus, ok := msg.(FocusMsg); ok && focus.Focused {
			focused = true
		}
	}
	if !closed {
		t.Error("replaced card did not receive ClosedMsg")
	}
	if !focused {
		t.Error("replacement card did not receive FocusMsg(true)")
	}
}

// TestATabReplacedDuringItsUpdateStaysReplaced verifies Tabs.keep preserves a card replaced mid-Update.
func TestATabReplacedDuringItsUpdateStaysReplaced(t *testing.T) {
	old, returned, next := &heard{}, &heard{}, &heard{}
	g := &Tabs{cards: []Card{old, &heard{}}}
	g.keep(0, old, returned)
	if g.cards[0] != Card(returned) {
		t.Fatalf("tab 0 = %T, want returned card", g.cards[0])
	}
	g.cards[0] = next
	g.keep(0, returned, returned)
	if g.cards[0] != Card(next) {
		t.Fatalf("tab 0 = %T after replacement, want next", g.cards[0])
	}
}
