package app

import (
	"strconv"
	"strings"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

// pasted adds the rows for a user's message with long pastes folded into chips: the message as typed, then a fold for each paste, a block
// apart, that opens to show the paste's text one nest step in. The folds start folded unless the user showed the pastes. It reports false
// when the message was sent as typed, or when its pastes can't be read back.
func (d *drawer) pasted(id string, message *sessionsv1.Message) bool {
	shown := message.GetShown()
	if shown == "" {
		return false
	}
	pastes, ok := cards.Unfolded(shown, message.GetText())
	if !ok {
		return false
	}
	c := d.c
	d.quote(c.markup("> "+strings.ReplaceAll(shown, "\n", "\n> "), d.span()))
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

// Shows or hides the pastes of every message the user sent, what the paste key does when the prompt holds no chip. Each fold clicked
// before goes back to that
func (c *chat) foldSent() {
	c.pastesOpen = !c.pastesOpen
	for id := range c.folds {
		if strings.Contains(id, ":paste") {
			delete(c.folds, id)
		}
	}
	c.painted.all = true
}
