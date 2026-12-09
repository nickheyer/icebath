package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/summary/turns"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// followSummary follows the Reply summary setting, which covers the replies in all windows on this terminal. A change moves the shown
// settings count, so every window draws its transcript again
func (d *desk) followSummary(_ *tui.Kit, value string) tea.Cmd {
	off := !cast.ToBool(strings.TrimSpace(value))
	if off != d.unsummed {
		d.unsummed, d.shownRead = off, d.shownRead+1
	}
	return nil
}

// summary draws a line under the entry when the entry closes a turn and Reply summary is on: what the reply did, how long it took, its
// tokens and its cost. The line shows at every transcript detail level, folded or open, because it is a separate line
func (d *drawer) summary(i int) {
	if d.c.desk.unsummed {
		return
	}
	if line := d.c.log.closing(i); line != "" {
		d.gap()
		d.text("", line, d.dim)
	}
}

// closing returns the summary line for the turn that entry i ends, or an empty string when entry i does not end a turn. A turn ends at the
// entry before the next user message that the transcript shows, or at the last entry once no reply runs. The turn starts at the last shown
// user message up to entry i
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

// shownPrompt reports whether the message is a user message that the transcript shows, which begins a turn
func shownPrompt(message *sessionsv1.Message) bool {
	return message.GetRole() == sessionsv1.Role_ROLE_USER && message.GetDisplay() != "hidden"
}
