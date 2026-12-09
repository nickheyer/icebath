package wm

import (
	"testing"

	tea "charm.land/bubbletea/v2"
)

// named is a card with its own title that records every message sent to it.
type named struct {
	heard
	title string
}

func (c *named) Title() string { return c.title }

func (c *named) Update(msg tea.Msg) (Card, tea.Cmd) {
	c.got = append(c.got, msg)
	return c, nil
}

// swapping is a card that replaces itself with another card when it receives swapMsg, and its update still returns the card itself, the
// way a normal update does.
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

// A card that replaces itself while it handles a message leaves the other card in its window, focused, and is told that it closed
func TestACardReplacesItselfInItsWindow(t *testing.T) {
	m := stage(t, 80, 30)
	next := &named{title: "next"}
	old := &swapping{named: named{title: "old"}, model: m, next: next}
	m.Open(m.Active(), old)
	e := m.entryOf(old)
	if e == nil {
		t.Fatal("the card was not opened")
	}
	m.send(e, swapMsg{})
	if e.card != Card(next) {
		t.Fatalf("the window shows %T after its card replaced itself, want the card put in its place", e.card)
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
		t.Error("the replaced card was not told that it closed")
	}
	if !focused {
		t.Error("the card put in its place was not focused")
	}
}

// A tab keeps the card its update returned, except when the tab was replaced while it handled the message
func TestATabReplacedDuringItsUpdateStaysReplaced(t *testing.T) {
	old, returned, next := &heard{}, &heard{}, &heard{}
	g := &Tabs{cards: []Card{old, &heard{}}}
	g.keep(0, old, returned)
	if g.cards[0] != Card(returned) {
		t.Fatalf("the tab shows %T, want the card its update returned", g.cards[0])
	}
	g.cards[0] = next
	g.keep(0, returned, returned)
	if g.cards[0] != Card(next) {
		t.Fatalf("the tab shows %T after it was replaced, want the card put in its place", g.cards[0])
	}
}
