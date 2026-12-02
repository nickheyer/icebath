package app

import (
	"strconv"
	"strings"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
)

// Rows of a message the person sent with long pastes folded into chips: the message as typed, then a fold for each paste that opens on the
// text it carried, folded unless the person showed the pastes; false for a message sent as typed, or one its pastes can't be read back from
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
	d.prose(c.markup("> "+strings.ReplaceAll(shown, "\n", "\n> "), d.w))
	for k, paste := range pastes {
		fold := id + ":paste" + strconv.Itoa(k)
		open := c.open(fold, c.pastesOpen)
		lines := strings.Split(paste.Text, "\n")
		d.fold(render.Dim(d.mark(open)+" Pasted text #"+strconv.Itoa(k+1)+" · "+strs.Count(len(lines), "line"), d.look), fold, open)
		if open {
			d.block(lines, false)
		}
	}
	return true
}

// Shows or hides the pastes of every message the person sent, what the paste key does when the prompt holds no chip; each fold clicked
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
