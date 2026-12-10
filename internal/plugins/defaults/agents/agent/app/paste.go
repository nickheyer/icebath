package app

import (
	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
)

// imageAction is the keymap action ID for attaching a clipboard image.
const imageAction = "session.image"

// pasteKeys defines the keymap action for pasting clipboard images.
var pasteKeys = []keys.Action{
	{ID: imageAction, Context: keys.Session, Label: "paste image", Doc: "Attach the image on the clipboard to the message, as /paste does"},
}

// paste attaches the clipboard image to the draft message.
func (c *chat) paste(argument string) (tea.Cmd, bool) {
	if argument != "" {
		c.say("/paste "+argument, "Usage: /paste. Attaches the clipboard image to your draft message.")
		return nil, true
	}
	return c.composer.PasteImage(), true
}
