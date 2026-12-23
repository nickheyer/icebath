package turns

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// TestMemberSessionOfARoom verifies that sessionOf reuses only existing room sessions belonging to the member's profile and room source.
func TestMemberSessionOfARoom(t *testing.T) {
	h := build(t)
	ctx := t.Context()
	r := h.runtime()
	found := h.room(t, "seats")
	ann, ok := found.Member("ann")
	if !ok {
		t.Fatalf("member ann in room seats: not found in %+v", found.Members)
	}
	title := "Room: " + found.Name
	kept, err := h.host.Store(h.host.Settings(ann.Profile))
	fine(t, "opening session store for "+ann.Profile, err)
	made := func(source, profile, title string) string {
		t.Helper()
		session, err := kept.Create(ctx, &sessionsv1.Session{Profile: profile, Source: source, Title: title, Hidden: true})
		fine(t, "creating "+source+" session for "+profile, err)
		return session.GetId()
	}
	seated := func(session string) {
		t.Helper()
		fine(t, "recording session "+session+" for ann", h.store.Seat(ctx, found.ID, ann.ID, session))
	}
	equal(t, "member without prior session", r.sessionOf(ctx, found, ann, title), "")
	own := made(room.Source, ann.Profile, title)
	seated(own)
	equal(t, "matching room session", r.sessionOf(ctx, found, ann, title), own)
	equal(t, "matching room session on second lookup", r.sessionOf(ctx, found, ann, title), own)
	chat := made("cli", ann.Profile, "")
	seated(chat)
	equal(t, "non-room session ignored", r.sessionOf(ctx, found, ann, title), "")
	stranger := made(room.Source, "work", "")
	seated(stranger)
	equal(t, "other-profile session ignored", r.sessionOf(ctx, found, ann, title), "")
	gone := made(room.Source, ann.Profile, "")
	seated(gone)
	_, err = kept.Delete(ctx, gone)
	fine(t, "deleting session", err)
	equal(t, "deleted session ignored", r.sessionOf(ctx, found, ann, title), "")
}
