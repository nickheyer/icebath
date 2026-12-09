package turns

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// A member answers in the session the room noted for it only while that session is still a session of the member's profile made for a
// room, as upstream's ensure_room_member_session takes only a bot_room row of the room: a session of another source, of another profile
// or one that is gone is never used again, and the member's next reply starts a session of its own
func TestMemberSessionOfARoom(t *testing.T) {
	h := build(t)
	ctx := t.Context()
	r := h.runtime()
	found := h.room(t, "seats")
	ann, ok := found.Member("ann")
	if !ok {
		t.Fatalf("reading the member ann of the room seats: expected the seat, got none in %+v", found.Members)
	}
	title := "Room: " + found.Name
	kept, err := h.host.Store(h.host.Settings(ann.Profile))
	fine(t, "opening the session store of the profile "+ann.Profile, err)
	made := func(source, profile, title string) string {
		t.Helper()
		session, err := kept.Create(ctx, &sessionsv1.Session{Profile: profile, Source: source, Title: title, Hidden: true})
		fine(t, "making a session from "+source+" of the profile "+profile, err)
		return session.GetId()
	}
	seated := func(session string) {
		t.Helper()
		fine(t, "noting the session "+session+" for ann", h.store.Seat(ctx, found.ID, ann.ID, session))
	}
	equal(t, "the session of a member that never answered", r.sessionOf(ctx, found, ann, title), "")
	own := made(room.Source, ann.Profile, title)
	seated(own)
	equal(t, "the session made for the room", r.sessionOf(ctx, found, ann, title), own)
	equal(t, "the session made for the room, asked again", r.sessionOf(ctx, found, ann, title), own)
	chat := made("cli", ann.Profile, "")
	seated(chat)
	equal(t, "a session of the profile that was not made for a room", r.sessionOf(ctx, found, ann, title), "")
	stranger := made(room.Source, "work", "")
	seated(stranger)
	equal(t, "a session made for a room by another profile", r.sessionOf(ctx, found, ann, title), "")
	gone := made(room.Source, ann.Profile, "")
	seated(gone)
	_, err = kept.Delete(ctx, gone)
	fine(t, "deleting the session the member answered in", err)
	equal(t, "a session that is gone", r.sessionOf(ctx, found, ann, title), "")
}
