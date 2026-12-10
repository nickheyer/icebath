package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/summary/turns"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// followSummary tracks the Reply summary setting across all windows and triggers a transcript redraw on change.
func (d *desk) followSummary(_ *tui.Kit, value string) tea.Cmd {
	off := !cast.ToBool(strings.TrimSpace(value))
	if off != d.unsummed {
		d.unsummed, d.shownRead = off, d.shownRead+1
	}
	return nil
}

// summary renders a turn-closing summary line (actions, duration, tokens, cost) when Reply summary is enabled.
func (d *drawer) summary(i int) {
	if d.c.desk.unsummed {
		return
	}
	if line := d.c.log.closing(i); line != "" {
		d.gap()
		d.text("", line, d.dim)
	}
}

// closing returns the summary line for the turn ending at entry i, or "" if entry i does not close a turn.
func (t *transcript) closing(i int) string {
	if i < 0 || i >= len(t.entries) {
		return ""
	}
	if next := i + 1; next < len(t.entries) {
		if !shownPrompt(t.entries[next].message) {
			return ""
		}
	} else if t.busy {
		return ""
	}
	start := i
	for start >= 0 && !shownPrompt(t.entries[start].message) {
		start--
	}
	if start < 0 {
		return ""
	}
	var messages []*sessionsv1.Message
	for _, e := range t.entries[start : i+1] {
		if e.message != nil && !e.message.GetRemoved() {
			messages = append(messages, e.message)
		}
	}
	return turns.Line(messages)
}

// shownPrompt reports whether message is a visible user prompt that begins a turn.
func shownPrompt(message *sessionsv1.Message) bool {
	return message.GetRole() == sessionsv1.Role_ROLE_USER && message.GetDisplay() != "hidden"
}
