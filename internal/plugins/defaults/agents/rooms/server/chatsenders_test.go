package server

import (
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// TestChatSendersPostWhateverTheirChatAppCallsThem verifies that a chat sender posts to a room through Send whatever characters and
// length their chat app's user ID has, under an actor ID that stands for that ID, with the message carrying who they are, and that
// the user at this computer still posts as local with no sender on the message.
func TestChatSendersPostWhateverTheirChatAppCallsThem(t *testing.T) {
	v := ownerVerbs(t)
	ctx := t.Context()
	ownerMade(t, v, "team", "Release")
	for _, id := range []string{"@user-a:server-a.example", "user-a@server-a.example", "+15550100", "bot:host-b/profile-b", "user a=b",
		strings.Repeat("u", tools.MaxAuthorField)} {
		by := tools.Author{ID: id, Name: "User A"}
		event, _, err := v.Send(tools.WithAuthor(ctx, by), ownerFrom, "team", "", "", "", "Hello.", nil)
		testFine(t, "sending as chat sender "+id, err)
		if event.Actor.ID != room.ChatID(id) || len(event.Actor.ID) != len(room.ChatActor)+32 || event.Actor.Name != "User A" {
			t.Errorf("actor of a message by chat sender %q = %+v, want the ID that stands for them and their name", id, event.Actor)
		}
		if said, ok := event.Payload.(room.Message); !ok || said.By != by {
			t.Errorf("message by chat sender %q carries %+v, want the sender", id, event.Payload)
		}
	}
	event, _, err := v.Send(ctx, ownerFrom, "team", "", "", "", "Hello.", nil)
	testFine(t, "sending as the user at this computer", err)
	if said, ok := event.Payload.(room.Message); !ok || event.Actor.ID != "local" || said.By != (tools.Author{}) {
		t.Errorf("message by the user at this computer = %+v by %+v, want local with no sender", event.Payload, event.Actor)
	}
}
