package turns

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// binding encodes the canonical transport binding JSON for a room seat.
func (r *Runtime) binding(found room.Room, member room.Member, owner string) string {
	// Marshaling string maps cannot fail.
	text, _ := jsonx.Dumps(map[string]any{"authority": found.Authority, "member": member.ID, "owner": owner, "profile": member.Profile,
		"room": found.ID}, jsonx.Style{Compact: true, Sorted: true})
	return string(text)
}

// bind associates a session with a room seat at the current epoch; fails with room.ErrOwner if unowned or bound to another seat.
func (r *Runtime) bind(ctx context.Context, found room.Room, member room.Member, session string) error {
	owner, ok, err := r.store.Owner(ctx, found.ID)
	switch {
	case err != nil:
		return err
	case !ok:
		return room.ErrOwner
	}
	return r.store.BindTransport(ctx, found.Epoch, found.ID, session, r.binding(found, member, owner))
}

// bound reports whether session is unbound or bound specifically to this room seat.
func (r *Runtime) bound(ctx context.Context, found room.Room, member room.Member, session string) bool {
	stored, ok, err := r.store.Transport(ctx, session)
	if err == nil && !ok {
		return true
	}
	var owner string
	var owned bool
	if err == nil {
		owner, owned, err = r.store.Owner(ctx, found.ID)
	}
	if err != nil {
		r.troubled(ctx, err, "Failed to read transport binding for room member session; skipping session")
		return false
	}
	return owned && stored == r.binding(found, member, owner)
}
