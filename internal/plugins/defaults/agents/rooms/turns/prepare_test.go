package turns

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// TestRevised verifies that revised ignores log-only advances and flags revision changes such as roster edits.
func TestRevised(t *testing.T) {
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	store := room.New(cfg, nil)
	t.Cleanup(func() { store.Close() })
	r := &Runtime{store: store}
	ctx := t.Context()
	members, err := policy.Seat([]room.Member{{Profile: "ann"}, {Profile: "bob"}}, nil)
	fine(t, "seating members", err)
	made, _, err := store.Create(ctx, room.Spec{ID: "talk", Name: "Talk", Members: members})
	fine(t, "creating room", err)
	check := func(what string, found room.Room, want step) {
		t.Helper()
		shot, err := store.Snapshot(ctx, "talk")
		fine(t, "reading snapshot "+what, err)
		came, err := r.revised(ctx, found, shot)
		fine(t, "checking revision "+what, err)
		equal(t, "step "+what, came, want)
	}
	check("right after room read", made, stepNone)
	draft, err := policy.Say(made, "m1", room.Actor{}, "", "Hello.", nil)
	fine(t, "drafting message", err)
	_, _, err = store.Append(ctx, draft)
	fine(t, "appending message", err)
	check("after log-only message append", made, stepNone)
	read, err := store.Room(ctx, "talk", false)
	fine(t, "reading room before roster edit", err)
	edited, _, err := store.ReplaceMembers(ctx, read.Binding(), "roster", []room.Member{members[0], {ID: "cat", Profile: "cat",
		Handle: "cat"}}, read.Revision, read.Latest, true)
	fine(t, "editing roster", err)
	check("after roster edit", read, stepClashed)
	check("with fresh room read after roster edit", edited, stepNone)
}
