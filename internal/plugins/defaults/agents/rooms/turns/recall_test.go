package turns

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// recallHeld holds the revoke of each grant given for the seat of the member in bob's room, to be sent to the address given, as the
// grants of a seat given again while they still served are held
func recallHeld(t *testing.T, h *remoteHouse, member, address string, grants ...string) {
	t.Helper()
	later := time.Now().Add(time.Hour)
	for _, grant := range grants {
		remoteFine(t, "holding the revoke of "+grant, h.runtime.store.HoldRevoke(t.Context(), h.found.ID, member, address, grant, later))
	}
}

// recallGiven gives bob's room up to the icebath install:near, as a peer that took it over at the epoch after the room's answers
func recallGiven(t *testing.T, h *remoteHouse) {
	t.Helper()
	_, err := h.runtime.store.Demote(t.Context(), h.found.ID, "install:near", h.found.Epoch+1)
	remoteFine(t, "giving bob's room up to another icebath", err)
}

// recallKept gives the revokes of bob's room by the grant each revokes: those due to be sent, and those held for the room
func recallKept(t *testing.T, h *remoteHouse, what string) (map[string]room.Owed, map[string]room.Owed) {
	t.Helper()
	ctx := t.Context()
	listed, err := h.runtime.store.DueRevokes(ctx, 8)
	remoteFine(t, "reading the due revokes "+what, err)
	due := map[string]room.Owed{}
	for _, owed := range listed {
		if owed.Room == h.found.ID {
			due[owed.Grant] = owed
		}
	}
	listed, err = h.runtime.store.HeldRevokes(ctx, h.found.ID)
	remoteFine(t, "reading the held revokes "+what, err)
	held := map[string]room.Owed{}
	for _, owed := range listed {
		held[owed.Grant] = owed
	}
	return due, held
}

// recallUnlinked checks that bob's room keeps no link
func recallUnlinked(t *testing.T, h *remoteHouse, what string) {
	t.Helper()
	links, err := h.runtime.store.Links(t.Context(), h.found.ID)
	remoteFine(t, "reading the links of bob's room "+what, err)
	if len(links) != 0 {
		t.Errorf("the links of bob's room %s: expected none, got %v", what, links)
	}
}

// recallOwes reports whether this icebath owes or holds any grant revoke
func recallOwes(t *testing.T, h *remoteHouse, what string) bool {
	t.Helper()
	owes, err := h.runtime.store.OwesRevokes(t.Context())
	remoteFine(t, "asking whether a revoke is owed "+what, err)
	return owes
}

// The revokes held for a room are sent at once when its seats are taken back, more of them than are sent at a time included. One that
// bob's icebath takes, or refuses as a grant it can't verify, is forgotten. One that fails, a refusal for a change of what the profile
// may do among them, stays held with the failure counted, and waits for the room rather than for the look at the rooms until the links
// of the room are retired with their grants owed. That makes it due at once, and the look sends it again
func TestRetainedRevokesAreSentAtOnce(t *testing.T) {
	t.Run("held revokes that land are forgotten and those that fail are due once the links are retired", func(t *testing.T) {
		far, sent := remoteRevokes(t)
		h := remoteSeated(t, far.URL, room.LinkReady)
		ctx := t.Context()
		grant := h.linked(t).Grant
		recallHeld(t, h, h.member.ID, far.URL, "fine", "gone", "down", "policy")
		missed, err := h.runtime.Retained(ctx, h.found.ID)
		remoteFine(t, "sending the held revokes", err)
		remoteSame(t, "the held revokes that did not land", missed, 2)
		for _, each := range []string{"fine", "gone", "down", "policy"} {
			remoteSame(t, "the sends of the held "+each, sent(each), 1)
		}
		remoteSame(t, "the sends of the grant of bob's link while the room keeps it", sent(grant), 0)
		due, held := recallKept(t, h, "once the held revokes were sent")
		remoteSame(t, "the revokes due while the room keeps its links", len(due), 0)
		remoteSame(t, "the revokes still held", len(held), 2)
		for _, each := range []string{"down", "policy"} {
			kept, ok := held[each]
			remoteSame(t, "the held revoke of "+each+" kept", ok, true)
			remoteSame(t, "the held revoke of "+each+" waits for the room", kept.Held, true)
			remoteSame(t, "the failed sends the held revoke of "+each+" carries", kept.Attempts, 1)
		}
		_, err = h.runtime.store.RetireLinks(ctx, h.found.ID, true, nil)
		remoteFine(t, "retiring the links of bob's room with their grants owed", err)
		due, held = recallKept(t, h, "once the links were retired")
		remoteSame(t, "the revokes held once the links were retired", len(held), 0)
		remoteSame(t, "the revokes due once the links were retired", len(due), 3)
		for _, each := range []string{"down", "policy", grant} {
			_, ok := due[each]
			remoteSame(t, "a revoke due once the links were retired", ok, true)
		}
		h.runtime.revokeOwed(ctx)
		remoteSame(t, "the sends of down once it was due", sent("down"), 2)
		remoteSame(t, "the sends of policy once it was due", sent("policy"), 2)
		remoteSame(t, "the sends of the grant of bob's link once it was owed", sent(grant), 1)
		remoteSame(t, "the sends of the held revoke that was taken", sent("fine"), 1)
		remoteSame(t, "the sends of the held revoke refused as a grant that can't be verified", sent("gone"), 1)
	})
	t.Run("more held revokes than are sent at a time are each sent", func(t *testing.T) {
		far, sent := remoteRevokes(t)
		h := remoteSeated(t, far.URL, room.LinkReady)
		ctx := t.Context()
		missed, err := h.runtime.Retained(ctx, h.found.ID)
		remoteFine(t, "sending the held revokes of a room that holds none", err)
		remoteSame(t, "the held revokes that did not land of a room that holds none", missed, 0)
		var grants []string
		for _, member := range []string{"bob", "carol", "dave"} {
			for i := range 4 {
				grant := member + "-held-" + strconv.Itoa(i)
				grants = append(grants, grant)
				recallHeld(t, h, member, far.URL, grant)
			}
		}
		if len(grants) <= revokesPerLook {
			t.Fatalf("the held revokes: expected more than %d, got %d", revokesPerLook, len(grants))
		}
		missed, err = h.runtime.Retained(ctx, h.found.ID)
		remoteFine(t, "sending the held revokes", err)
		remoteSame(t, "the held revokes that did not land", missed, 0)
		for _, each := range grants {
			remoteSame(t, "the sends of the held "+each, sent(each), 1)
		}
		_, held := recallKept(t, h, "once every held revoke landed")
		remoteSame(t, "the revokes still held once every one landed", len(held), 0)
	})
}

// Recall takes back the seats of a room this icebath gave up to another icebath: the revokes held for the room and the grant of every
// link it keeps are sent to the icebaths of their members at once. When every one of them landed, a grant the member icebath refuses
// as one it can't verify among them, the links are deleted and nothing is owed. When one did not, a held revoke or the revoke of a
// link's grant, the links are dropped with every grant they held owed, the held revoke that failed is due with them, and the look at
// the rooms sends each again. A room this icebath hosts keeps its seats
func TestRecallTakesBackTheSeatsOfARoomGivenUp(t *testing.T) {
	t.Run("every revoke lands", func(t *testing.T) {
		far, sent := remoteRevokes(t)
		h := remoteSeated(t, far.URL, room.LinkReady)
		ctx := t.Context()
		grant := h.linked(t).Grant
		recallHeld(t, h, h.member.ID, far.URL, "fine", "gone")
		recallGiven(t, h)
		remoteFine(t, "taking back the seats of bob's room", h.runtime.Recall(ctx, h.found.ID))
		remoteSame(t, "the sends of the grant of bob's link", sent(grant), 1)
		remoteSame(t, "the sends of the held revoke that was taken", sent("fine"), 1)
		remoteSame(t, "the sends of the held revoke refused as a grant that can't be verified", sent("gone"), 1)
		recallUnlinked(t, h, "once every revoke landed")
		if recallOwes(t, h, "once every revoke landed") {
			t.Error("the revokes once every one landed: expected nothing owed, got a revoke owed")
		}
	})
	t.Run("a link's grant the member icebath refuses as one it can't verify is done with", func(t *testing.T) {
		far, sent := remoteRevokes(t)
		h := remoteSeated(t, far.URL, room.LinkReady)
		ctx := t.Context()
		kept := h.linked(t)
		kept.Grant = "gone"
		remoteFine(t, "keeping bob's link with a grant past its time", h.runtime.store.SaveLink(ctx, kept))
		recallGiven(t, h)
		remoteFine(t, "taking back the seats of bob's room", h.runtime.Recall(ctx, h.found.ID))
		remoteSame(t, "the sends of the grant past its time", sent("gone"), 1)
		recallUnlinked(t, h, "once the grant past its time was refused")
		if recallOwes(t, h, "once the grant past its time was refused") {
			t.Error("the revokes once the grant past its time was refused: expected nothing owed, got a revoke owed")
		}
	})
	t.Run("a held revoke does not land", func(t *testing.T) {
		far, sent := remoteRevokes(t)
		h := remoteSeated(t, far.URL, room.LinkReady)
		ctx := t.Context()
		grant := h.linked(t).Grant
		recallHeld(t, h, h.member.ID, far.URL, "fine", "down")
		recallGiven(t, h)
		remoteFine(t, "taking back the seats of bob's room", h.runtime.Recall(ctx, h.found.ID))
		for _, each := range []string{grant, "fine", "down"} {
			remoteSame(t, "the sends of a grant of bob's seat", sent(each), 1)
		}
		recallUnlinked(t, h, "once a held revoke did not land")
		due, held := recallKept(t, h, "once a held revoke did not land")
		remoteSame(t, "the revokes still held once a held revoke did not land", len(held), 0)
		remoteSame(t, "the revokes due once a held revoke did not land", len(due), 2)
		owedLink, ok := due[grant]
		remoteSame(t, "the grant of bob's link owed once a held revoke did not land", ok, true)
		remoteSame(t, "where the revoke of the grant of bob's link is sent", owedLink.URL, far.URL)
		owedDown, ok := due["down"]
		remoteSame(t, "the held revoke that did not land owed", ok, true)
		remoteSame(t, "the failed sends the revoke that did not land carries", owedDown.Attempts, 1)
		if _, ok := due["fine"]; ok {
			t.Error("the revokes due once a held revoke did not land: expected the held revoke that landed forgotten, got it owed")
		}
		h.runtime.revokeOwed(ctx)
		remoteSame(t, "the sends of the grant of bob's link once it was owed", sent(grant), 2)
		remoteSame(t, "the sends of down once it was owed", sent("down"), 2)
		remoteSame(t, "the sends of the held revoke that landed", sent("fine"), 1)
		if !recallOwes(t, h, "once the look sent the owed revokes") {
			t.Error("the revoke of down, which failed again: expected it still owed, got nothing owed")
		}
	})
	t.Run("the revoke of a link's grant does not land", func(t *testing.T) {
		far, sent := remoteRevokes(t)
		away := closedAddress(t)
		h := remoteSeated(t, away, room.LinkReady)
		ctx := t.Context()
		grant := h.linked(t).Grant
		recallHeld(t, h, h.member.ID, far.URL, "fine")
		recallGiven(t, h)
		remoteFine(t, "taking back the seats of bob's room", h.runtime.Recall(ctx, h.found.ID))
		remoteSame(t, "the sends of the held revoke that was taken", sent("fine"), 1)
		recallUnlinked(t, h, "once the revoke of a link's grant did not land")
		due, held := recallKept(t, h, "once the revoke of a link's grant did not land")
		remoteSame(t, "the revokes still held once the revoke of a link's grant did not land", len(held), 0)
		remoteSame(t, "the revokes due once the revoke of a link's grant did not land", len(due), 1)
		owed, ok := due[grant]
		remoteSame(t, "the grant of bob's link owed", ok, true)
		remoteSame(t, "where the revoke of the grant of bob's link is sent", owed.URL, away)
	})
	t.Run("a room hosted here keeps its seats", func(t *testing.T) {
		far, sent := remoteRevokes(t)
		h := remoteSeated(t, far.URL, room.LinkReady)
		ctx := t.Context()
		grant := h.linked(t).Grant
		recallHeld(t, h, h.member.ID, far.URL, "fine")
		err := h.runtime.Recall(ctx, h.found.ID)
		if err == nil || !strings.Contains(err.Error(), "is hosted by this icebath") {
			t.Errorf("taking back the seats of a room hosted here: expected the refusal that the room is hosted here, got %v", err)
		}
		remoteSame(t, "the sends of the grant of bob's link", sent(grant), 0)
		remoteSame(t, "the sends of the held revoke", sent("fine"), 0)
		remoteSame(t, "the grant of bob's link kept", h.linked(t).Grant, grant)
		due, held := recallKept(t, h, "of a room hosted here")
		remoteSame(t, "the revokes due of a room hosted here", len(due), 0)
		_, ok := held["fine"]
		remoteSame(t, "the held revoke of a room hosted here kept", ok, true)
	})
}
