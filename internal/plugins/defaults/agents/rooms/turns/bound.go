package turns

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// The transport binding of a member's session: the one room seat the session serves, named by the host of the room, the room, the
// member, the profile that answers from the seat and the owner of the room, written as compact JSON with its keys sorted
func (r *Runtime) binding(found room.Room, member room.Member, owner string) string {
	// Text alone always has a JSON form
	text, _ := jsonx.Dumps(map[string]any{"authority": found.Authority, "member": member.ID, "owner": owner, "profile": member.Profile,
		"room": found.ID}, jsonx.Style{Compact: true, Sorted: true})
	return string(text)
}

// Binds the session to the member's seat in the room, fenced on the epoch the room is hosted at. A session bound to this seat before stays
// so. room.ErrOwner when the session serves another seat already, and when the room has no owner, as no seat of such a room binds a
// session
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

// Whether the session may serve the member's seat in the room: it is bound to no seat yet, or to this very one. A session bound to
// anything else may not, and neither may one whose binding could not be read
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
		r.troubled(ctx, err, "The seat a room member's session is bound to could not be read, so the member does not answer in that session")
		return false
	}
	return owned && stored == r.binding(found, member, owner)
}
