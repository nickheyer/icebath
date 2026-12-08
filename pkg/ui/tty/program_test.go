package tty

import (
	"context"
	"io"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

type wheelRecordModel struct {
	events []tea.Msg
	views  int
}

func (m *wheelRecordModel) Init() tea.Cmd { return nil }

func (m *wheelRecordModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	m.events = append(m.events, msg)
	return m, nil
}

func (m *wheelRecordModel) View() tea.View {
	m.views++
	return tea.NewView("ok")
}

func newTestHost(t *testing.T) (*host, *wheelRecordModel) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	inner := &wheelRecordModel{}
	p := NewProgram(ctx, inner)
	p.r = NewRenderer(io.Discard, 80, 24)
	close(p.done)
	h := &host{
		inner:    inner,
		p:        p,
		composed: time.Now(),
	}
	return h, inner
}

func TestHostWheelBurstPreservesAllEvents(t *testing.T) {
	h, inner := newTestHost(t)
	wheel := tea.MouseWheelMsg{Button: tea.MouseWheelDown, X: 12, Y: 8}

	const burst = 8
	for range burst {
		h.Update(wheel)
		h.View()
	}
	// Queued within one frame: no redundant View compositions yet.
	if inner.views != 0 {
		t.Fatalf("expected 0 view compositions while burst is buffered in-frame, got %d", inner.views)
	}

	// Frame boundary arrives: all queued wheel events must be delivered without loss.
	h.Update(composeMsg{})
	if len(inner.events) != burst {
		t.Fatalf("expected all %d wheel events delivered, got %d", burst, len(inner.events))
	}
	for i, got := range inner.events {
		if got != wheel {
			t.Fatalf("event %d = %#v, want %#v", i, got, wheel)
		}
	}
}

func TestHostWheelBurstFlushesInOrderBeforeOtherInput(t *testing.T) {
	h, inner := newTestHost(t)
	wheel := tea.MouseWheelMsg{Button: tea.MouseWheelUp, X: 5, Y: 4}
	key := tea.KeyPressMsg{Code: 'j', Text: "j"}

	const burst = 6
	for range burst {
		h.Update(wheel)
	}
	h.Update(key)

	if len(inner.events) != burst+1 {
		t.Fatalf("expected %d events (6 wheels + 1 key), got %d", burst+1, len(inner.events))
	}
	for i := range burst {
		if inner.events[i] != wheel {
			t.Fatalf("event %d = %#v, want %#v", i, inner.events[i], wheel)
		}
	}
	if inner.events[burst] != key {
		t.Fatalf("final event = %#v, want %#v", inner.events[burst], key)
	}
}
