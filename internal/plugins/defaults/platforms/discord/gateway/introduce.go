package gateway

import (
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
)

// voicedNote tells the agent where the voice channel state reaches it: the gateway adds a voice room note to the current message
// whenever the bot joins, leaves or the people in the room change.
const voicedNote = "When you join or leave a voice channel, or who is in it changes, the current message says so in a " +
	"[You are in voice room ...] note."

// apilessNote is what the agent may not promise while the Discord tools are not offered.
const apilessNote = "You have no access to Discord's own API here: you cannot search channel history, pin messages, manage roles or " +
	"list members, so do not promise to."

// Introduce returns the Discord line of chat's instructions. While the Discord tools are offered it names the IDs they take for this
// chat: the server, the channel, and in a thread the parent channel and the thread, whose ID is the channel_id the tools read and post
// in. Otherwise it says Discord's own API is out of reach. Either way it says where voice channel state comes from.
func (b *bot) Introduce(chat gateway.Chat) string {
	var line strings.Builder
	if b.toolsOffered() {
		line.WriteString("Discord IDs for the Discord tools:")
		if chat.Scope != "" {
			line.WriteString(" server `" + chat.Scope + "`;")
		}
		if chat.Thread != "" {
			line.WriteString(" parent channel `" + chat.ID + "`; thread `" + chat.Thread + "`, which is the channel_id to use for this " +
				"thread.")
		} else {
			line.WriteString(" channel `" + chat.ID + "`.")
		}
		line.WriteString(" The ID of the message you answer comes with that message; use it as message_id to reply to, react to or " +
			"pin it. ")
	} else {
		line.WriteString(apilessNote + " ")
	}
	line.WriteString(voicedNote)
	return line.String()
}
