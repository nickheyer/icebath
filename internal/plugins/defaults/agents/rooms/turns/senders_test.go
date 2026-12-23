package turns

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// signed returns the actor and the message a chat sender posts through /room: an actor ID standing for their chat author ID, and the
// message carrying who they are.
func signed(t *testing.T, found room.Room, client string, by tools.Author) room.Draft {
	t.Helper()
	draft, err := policy.Say(found, client, room.Actor{Kind: room.ActorUser, ID: room.ChatID(by.ID), Name: by.Name}, "", "Please tidy the notes.",
		nil)
	fine(t, "drafting message "+client, err)
	said := draft.Payload.(room.Message)
	said.By = by
	draft.Payload = said
	return draft
}

// Verify that a reply runs as whoever posted the message that started its discussion: the user at this computer as the local user, a
// chat sender who posted through /room as that sender whatever characters their chat app's ID has, another icebath as a bot naming
// it, and a chat actor whose message names no sender as an author of its own, never as the local user.
func TestRepliesRunAsWhoeverStartedTheDiscussion(t *testing.T) {
	h := build(t)
	ctx := t.Context()
	r := h.runtime()
	found := h.room(t, "senders")
	said := func(client string, actor room.Actor) room.Draft {
		t.Helper()
		draft, err := policy.Say(found, client, actor, "", "Please tidy the notes.", nil)
		fine(t, "drafting message "+client, err)
		return draft
	}
	chatSender := tools.Author{ID: "@user-a:server-a.example", Name: "User A"}
	unsigned := room.Actor{Kind: room.ActorUser, ID: room.ChatID("user-b"), Name: "User B"}
	for _, c := range []struct {
		client string
		draft  room.Draft
		want   tools.Author
	}{
		{"m1", said("m1", person), tools.Author{}},
		{"m2", signed(t, found, "m2", chatSender), chatSender},
		{"m3", said("m3", room.Actor{Kind: room.ActorUser, ID: room.PeerActor + "install-b", Name: "Host B"}),
			tools.Author{ID: tools.BotID(found.ID, "install-b"), Name: "Host B", Bot: true}},
		{"m4", said("m4", unsigned), tools.Author{ID: unsigned.ID, Name: "User B"}},
	} {
		posted, _, err := h.store.Append(ctx, c.draft)
		fine(t, "appending message "+c.client, err)
		by, err := r.sender(ctx, found, posted.Seq)
		fine(t, "reading the sender of "+c.client, err)
		equal(t, "sender of "+c.client, by, c.want)
	}
}

// Verify that every member reply to a discussion a chat sender started through /room runs as that sender, and that a discussion the
// user at this computer started runs as before with no sender.
func TestMemberRepliesCarryTheChatSender(t *testing.T) {
	h := build(t)
	ctx := t.Context()
	h.hosted()
	for _, c := range []struct {
		id   string
		want tools.Author
	}{
		{"chatted", tools.Author{ID: "+15550100", Name: "User A"}},
		{"typed", tools.Author{}},
	} {
		found := h.room(t, c.id)
		draft, err := policy.Say(found, "m1", person, "", "Is anyone here?", nil)
		fine(t, "drafting message in room "+c.id, err)
		if c.want != (tools.Author{}) {
			draft = signed(t, found, "m1", c.want)
		}
		_, _, err = h.store.Append(ctx, draft)
		fine(t, "appending message in room "+c.id, err)
		h.nudge(t, found.Binding(), "a message")
		h.quiet(t, c.id)
		runs := h.agent.runs(c.id)
		if len(runs) == 0 {
			t.Fatalf("room %s: no member replied", c.id)
		}
		for _, run := range runs {
			equal(t, "author of reply "+run.Origin+" in room "+c.id, run.Author, c.want)
		}
	}
}
