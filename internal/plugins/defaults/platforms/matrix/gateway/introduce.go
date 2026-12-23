package gateway

import (
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// titleShown caps the room name quoted into the instructions, which is a label people chose, not something to follow.
const titleShown = 240

// Introduce returns the Matrix line of chat's instructions: the room and thread the session belongs to, so the agent keeps each turn to
// them. The room name is quoted as a label.
func (a *account) Introduce(chat gateway.Chat) string {
	var line strings.Builder
	line.WriteString("This conversation is in the Matrix room ")
	if title := strings.TrimSpace(chat.Title); title != "" {
		line.WriteString(strconv.Quote(strs.Head(title, titleShown)) + " ")
	}
	line.WriteString("with ID `" + chat.ID + "`")
	if chat.Thread != "" {
		line.WriteString(", in the thread `" + chat.Thread + "`")
	}
	line.WriteString(". Treat this turn as scoped to this Matrix room and thread only. Do not assume an unresolved reference is about " +
		"another room or project unless the person says so.")
	return line.String()
}
