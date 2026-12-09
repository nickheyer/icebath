package turns

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// revised reads the room again only when the snapshot passed the room read, and reports a clash only when the room revision moved
// meanwhile, the way a roster edit moves it, so the policy never plans with a roster that the room no longer seats
func TestRevised(t *testing.T) {
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	store := room.New(cfg, nil)
	t.Cleanup(func() { store.Close() })
	r := &Runtime{store: store}
	ctx := t.Context()
	members, err := policy.Seat([]room.Member{{Profile: "ann"}, {Profile: "bob"}}, nil)
	fine(t, "seating the members", err)
	made, _, err := store.Create(ctx, room.Spec{ID: "talk", Name: "Talk", Members: members})
	fine(t, "making the room", err)
	check := func(what string, found room.Room, want step) {
		t.Helper()
		shot, err := store.Snapshot(ctx, "talk")
		fine(t, "reading the snapshot "+what, err)
		came, err := r.revised(ctx, found, shot)
		fine(t, "checking the room "+what, err)
		equal(t, "the step "+what, came, want)
	}
	check("right after the room read", made, stepNone)
	draft, err := policy.Say(made, "m1", room.Actor{}, "", "Hello.", nil)
	fine(t, "drafting a message", err)
	_, _, err = store.Append(ctx, draft)
	fine(t, "posting a message", err)
	check("after a message that moved only the log", made, stepNone)
	read, err := store.Room(ctx, "talk", false)
	fine(t, "reading the room before the roster edit", err)
	edited, _, err := store.ReplaceMembers(ctx, read.Binding(), "roster", []room.Member{members[0], {ID: "cat", Profile: "cat",
		Handle: "cat"}}, read.Revision, read.Latest, true)
	fine(t, "editing the roster", err)
	check("after a roster edit", read, stepClashed)
	check("with the room read after the roster edit", edited, stepNone)
}
