package app

import (
	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
)

// Action of the chat that attaches the image on the clipboard to the message, as /paste does
const imageAction = "session.image"

// Actions of the chat's own in the key map that attach to the message being written: the image on the clipboard
var pasteKeys = []keys.Action{
	{ID: imageAction, Context: keys.Session, Label: "paste image", Doc: "Attach the image on the clipboard to the message, as /paste does",
		Default: []string{"alt+v"}},
}

// /paste: attaches the image on the clipboard to the message being written, as its label at the cursor
func (c *chat) paste(argument string) (tea.Cmd, bool) {
	if argument != "" {
		c.say("/paste "+argument, "Usage: /paste. It attaches the image on the clipboard to the message you are writing.")
		return nil, true
	}
	return c.composer.PasteImage(), true
}
