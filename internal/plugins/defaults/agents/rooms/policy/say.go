package policy

import (
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Say validates and builds a user message draft keyed by room.UserEventID(client), defaulting empty thread to Thread.
func Say(found room.Room, client string, from room.Actor, thread, text string, files []room.File) (room.Draft, error) {
	id, err := room.UserEventID(client)
	if err != nil {
		return room.Draft{}, err
	}
	if thread = strings.TrimSpace(thread); thread == "" {
		thread = Thread
	}
	if !shaped(thread) {
		return room.Draft{}, refused("%s is not a valid message thread. Thread names must start with a letter or digit and use up to %d "+
			"letters, digits, dots, dashes, underscores, or colons.", strconv.Quote(thread), MaxID)
	}
	text = strings.TrimSpace(text)
	switch {
	case !utf8.ValidString(text):
		return room.Draft{}, refused("Message text must be valid UTF-8.")
	case text == "" && len(files) == 0:
		return room.Draft{}, refused("A message must include text, files, or both.")
	case len(text) > MaxTextBytes:
		return room.Draft{}, refused("Message text is limited to %s. Share longer text as a file.", strs.Size(MaxTextBytes))
	}
	if from.Kind == "" {
		from.Kind = room.ActorUser
	}
	return room.Draft{Binding: found.Binding(), ID: id, Actor: from, Payload: room.Message{Thread: thread, Text: text, Files: files}}, nil
}
