package policy

import (
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The event of a message of the person: under room.UserEventID(client), so a message sent again under its client id is the same event;
// on Thread when it names none; its text trimmed, within MaxTextBytes, and not empty unless files come with it. Written by the person,
// as the actor given says who
func Say(found room.Room, client string, from room.Actor, thread, text string, files []room.File) (room.Draft, error) {
	id, err := room.UserEventID(client)
	if err != nil {
		return room.Draft{}, err
	}
	if thread = strings.TrimSpace(thread); thread == "" {
		thread = Thread
	}
	if !shaped(thread) {
		return room.Draft{}, refused("%s can't be the thread of a message. A thread is named by up to %d letters, digits, dots, dashes, "+
			"underscores and colons, starting with a letter or a digit.", strconv.Quote(thread), maxID)
	}
	text = strings.TrimSpace(text)
	switch {
	case !utf8.ValidString(text):
		return room.Draft{}, refused("A message is text, and this one holds bytes that are none.")
	case text == "" && len(files) == 0:
		return room.Draft{}, refused("A message has text, files or both.")
	case len(text) > MaxTextBytes:
		return room.Draft{}, refused("A message has up to %s of text. Share a longer text as a file.", strs.Size(MaxTextBytes))
	}
	if from.Kind == "" {
		from.Kind = room.ActorUser
	}
	return room.Draft{Binding: found.Binding(), ID: id, Actor: from, Payload: room.Message{Thread: thread, Text: text, Files: files}}, nil
}
