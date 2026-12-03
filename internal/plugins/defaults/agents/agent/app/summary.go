package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/summary/turns"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
)

// Follows Reply summary, which every window of the terminal draws its replies with, every window drawn again as it changes
func (d *desk) followSummary(_ *tui.Kit, value string) tea.Cmd {
	off := !cast.ToBool(strings.TrimSpace(value))
	if off != d.unsummed {
		d.unsummed, d.shownRead = off, d.shownRead+1
	}
	return nil
}

// Line under the entry when it closes a turn and Reply summary is on: what the reply did, how long it took, its tokens and its cost; in
// every detail of the transcript, folded or open, as it is one line of its own
func (d *drawer) summary(i int) {
	if d.c.desk.unsummed {
		return
	}
	if line := d.c.log.closing(i); line != "" {
		d.gap()
		d.add(render.Truncate(render.Dim(line, d.look), d.w, d.look))
	}
}

// The line closing the turn the entry ends, empty for an entry that ends none: a turn ends at the entry before the next message the person
// sent that the transcript shows, or at the last entry once no reply runs; it runs from the message of the person that began it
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

// Whether the message is one the person sent that the transcript shows, which begins a turn
func shownPrompt(message *sessionsv1.Message) bool {
	return message.GetRole() == sessionsv1.Role_ROLE_USER && message.GetDisplay() != "hidden"
}
