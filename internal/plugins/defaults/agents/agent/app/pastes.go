package app

import (
	"strconv"
	"strings"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/pasted"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// pasted renders a user message with collapsed paste chips and expandable paste blocks.
func (d *drawer) pasted(id string, message *sessionsv1.Message) bool {
	shown := message.GetShown()
	if shown == "" {
		return false
	}
	pastes, ok := pasted.Unfolded(shown, message.GetText())
	if !ok {
		return false
	}
	c := d.c
	d.quote(c.markup("> "+strings.ReplaceAll(safe(shown), "\n", "\n> "), d.span()))
	for k, paste := range pastes {
		fold := id + ":paste" + strconv.Itoa(k)
		open := c.open(fold, c.pastesOpen)
		lines := strings.Split(paste.Text, "\n")
		d.gap()
		d.foldText("Pasted text #"+strconv.Itoa(k+1)+" · "+strs.Count(len(lines), "line"), fold, open)
		if open {
			d.nested(func() {
				d.gap()
				d.block(lines, false)
			})
		}
	}
	return true
}

// foldSent toggles visibility of all folded pastes in sent user messages.
func (c *chat) foldSent() {
	c.pastesOpen = !c.pastesOpen
	for id := range c.folds {
		if strings.Contains(id, ":paste") {
			delete(c.folds, id)
		}
	}
	c.painted.all = true
}
