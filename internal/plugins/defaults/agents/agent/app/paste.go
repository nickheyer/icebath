package app

import (
	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
)

// imageAction is the window action that attaches the clipboard image to the message, like /paste
const imageAction = "session.image"

// pasteKeys lists the window key map actions that attach content to the message being written. Attaching the clipboard image is the only
// such action
var pasteKeys = []keys.Action{
	{ID: imageAction, Context: keys.Session, Label: "paste image", Doc: "Attach the image on the clipboard to the message, as /paste does"},
}

// paste handles /paste: it attaches the clipboard image to the message being written, shown as a label at the cursor. With an argument,
// it shows the usage instead
func (c *chat) paste(argument string) (tea.Cmd, bool) {
	if argument != "" {
		c.say("/paste "+argument, "Usage: /paste. It attaches the image on the clipboard to the message you are writing.")
		return nil, true
	}
	return c.composer.PasteImage(), true
}
