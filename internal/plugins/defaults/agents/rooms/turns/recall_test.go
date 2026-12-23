package turns

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// recallHeld records held grant revocations for member in bob's room.
func recallHeld(t *testing.T, h *remoteHouse, member, address string, grants ...string) {
	t.Helper()
	later := time.Now().Add(time.Hour)
	for _, grant := range grants {
		remoteFine(t, "holding revocation for "+grant, h.runtime.store.HoldRevoke(t.Context(), h.found.ID, member, address, grant, later))
	}
}

// recallGiven demotes bob's room to peer install:near at epoch+1.
func recallGiven(t *testing.T, h *remoteHouse) {
	t.Helper()
	_, err := h.runtime.store.Demote(t.Context(), h.found.ID, "install:near", h.found.Epoch+1)
	remoteFine(t, "demoting bob's room", err)
}

// recallKept returns due and held revocations for bob's room indexed by grant string.
func recallKept(t *testing.T, h *remoteHouse, what string) (map[string]room.Owed, map[string]room.Owed) {
	t.Helper()
	ctx := t.Context()
	listed, err := h.runtime.store.DueRevokes(ctx, 8)
	remoteFine(t, "reading due revocations "+what, err)
	due := map[string]room.Owed{}
	for _, owed := range listed {
		if owed.Room == h.found.ID {
			due[owed.Grant] = owed
		}
	}
	listed, err = h.runtime.store.HeldRevokes(ctx, h.found.ID)
	remoteFine(t, "reading held revocations "+what, err)
	held := map[string]room.Owed{}
	for _, owed := range listed {
		held[owed.Grant] = owed
	}
	return due, held
}

// recallUnlinked asserts that bob's room has zero remaining links.
func recallUnlinked(t *testing.T, h *remoteHouse, what string) {
	t.Helper()
	links, err := h.runtime.store.Links(t.Context(), h.found.ID)
	remoteFine(t, "reading links for bob's room "+what, err)
	if len(links) != 0 {
		t.Errorf("links for bob's room %s: expected none, got %v", what, links)
	}
}

// recallOwes reports whether any grant revocation is currently owed or held.
func recallOwes(t *testing.T, h *remoteHouse, what string) bool {
	t.Helper()
	owes, err := h.runtime.store.OwesRevokes(t.Context())
	remoteFine(t, "checking owed revocations "+what, err)
	return owes
}

// TestRetainedRevokesAreSentAtOnce verifies that Retained sends held revocations immediately, keeps failures held until links retire, and then promotes them to due revocations.
func TestRetainedRevokesAreSentAtOnce(t *testing.T) {
	t.Run("successful held revocations drop while failures become due on link retirement", func(t *testing.T) {
		far, sent := remoteRevokes(t)
		h := remoteSeated(t, far.URL, room.LinkReady)
		ctx := t.Context()
		grant := h.linked(t).Grant
		recallHeld(t, h, h.member.ID, far.URL, "fine", "gone", "down", "policy")
		missed, err := h.runtime.Retained(ctx, h.found.ID)
		remoteFine(t, "sending held revocations", err)
		remoteSame(t, "failed held revocations", missed, 2)
		for _, each := range []string{"fine", "gone", "down", "policy"} {
			remoteSame(t, "send count for held "+each, sent(each), 1)
		}
		remoteSame(t, "send count for active link grant", sent(grant), 0)
		due, held := recallKept(t, h, "after sending held revocations")
		remoteSame(t, "due revocations before link retirement", len(due), 0)
		remoteSame(t, "remaining held revocations", len(held), 2)
		for _, each := range []string{"down", "policy"} {
			kept, ok := held[each]
			remoteSame(t, "held revocation present for "+each, ok, true)
			remoteSame(t, "held flag for "+each, kept.Held, true)
			remoteSame(t, "attempt count for "+each, kept.Attempts, 1)
		}
		_, err = h.runtime.store.RetireLinks(ctx, h.found.ID, true, nil)
		remoteFine(t, "retiring links with owed revocations", err)
		due, held = recallKept(t, h, "after link retirement")
		remoteSame(t, "held revocations after retirement", len(held), 0)
		remoteSame(t, "due revocations after retirement", len(due), 3)
		for _, each := range []string{"down", "policy", grant} {
			_, ok := due[each]
			remoteSame(t, "due revocation present for "+each, ok, true)
		}
		h.runtime.revokeOwed(ctx)
		remoteSame(t, "send count for down", sent("down"), 2)
		remoteSame(t, "send count for policy", sent("policy"), 2)
		remoteSame(t, "send count for retired link grant", sent(grant), 1)
		remoteSame(t, "send count for accepted held grant", sent("fine"), 1)
		remoteSame(t, "send count for rejected expired held grant", sent("gone"), 1)
	})
	t.Run("more held revocations than batch size are all sent", func(t *testing.T) {
		far, sent := remoteRevokes(t)
		h := remoteSeated(t, far.URL, room.LinkReady)
		ctx := t.Context()
		missed, err := h.runtime.Retained(ctx, h.found.ID)
		remoteFine(t, "sending empty held revocations", err)
		remoteSame(t, "missed count when empty", missed, 0)
		var grants []string
		for _, member := range []string{"bob", "carol", "dave"} {
			for i := range 4 {
				grant := member + "-held-" + strconv.Itoa(i)
				grants = append(grants, grant)
				recallHeld(t, h, member, far.URL, grant)
			}
		}
		if len(grants) <= revokesPerLook {
			t.Fatalf("held revocations: expected > %d, got %d", revokesPerLook, len(grants))
		}
		missed, err = h.runtime.Retained(ctx, h.found.ID)
		remoteFine(t, "sending batched held revocations", err)
		remoteSame(t, "missed count", missed, 0)
		for _, each := range grants {
			remoteSame(t, "send count for held "+each, sent(each), 1)
		}
		_, held := recallKept(t, h, "after all held revocations succeeded")
		remoteSame(t, "remaining held revocations", len(held), 0)
	})
}

// TestRecallTakesBackTheSeatsOfARoomGivenUp verifies that Recall revokes held grants and links on demoted rooms, queuing failures as owed revocations while refusing locally hosted rooms.
func TestRecallTakesBackTheSeatsOfARoomGivenUp(t *testing.T) {
	t.Run("all revocations succeed", func(t *testing.T) {
		far, sent := remoteRevokes(t)
		h := remoteSeated(t, far.URL, room.LinkReady)
		ctx := t.Context()
		grant := h.linked(t).Grant
		recallHeld(t, h, h.member.ID, far.URL, "fine", "gone")
		recallGiven(t, h)
		remoteFine(t, "recalling seats", h.runtime.Recall(ctx, h.found.ID))
		remoteSame(t, "send count for link grant", sent(grant), 1)
		remoteSame(t, "send count for accepted held grant", sent("fine"), 1)
		remoteSame(t, "send count for expired held grant", sent("gone"), 1)
		recallUnlinked(t, h, "after recall succeeded")
		if recallOwes(t, h, "after recall succeeded") {
			t.Error("owed revocations after full recall: expected none")
		}
	})
	t.Run("expired link grant is treated as done", func(t *testing.T) {
		far, sent := remoteRevokes(t)
		h := remoteSeated(t, far.URL, room.LinkReady)
		ctx := t.Context()
		kept := h.linked(t)
		kept.Grant = "gone"
		remoteFine(t, "saving expired grant link", h.runtime.store.SaveLink(ctx, kept))
		recallGiven(t, h)
		remoteFine(t, "recalling seats", h.runtime.Recall(ctx, h.found.ID))
		remoteSame(t, "send count for expired grant", sent("gone"), 1)
		recallUnlinked(t, h, "after expired grant rejection")
		if recallOwes(t, h, "after expired grant rejection") {
			t.Error("owed revocations after expired grant rejection: expected none")
		}
	})
	t.Run("held revocation failure", func(t *testing.T) {
		far, sent := remoteRevokes(t)
		h := remoteSeated(t, far.URL, room.LinkReady)
		ctx := t.Context()
		grant := h.linked(t).Grant
		recallHeld(t, h, h.member.ID, far.URL, "fine", "down")
		recallGiven(t, h)
		remoteFine(t, "recalling seats", h.runtime.Recall(ctx, h.found.ID))
		for _, each := range []string{grant, "fine", "down"} {
			remoteSame(t, "send count for "+each, sent(each), 1)
		}
		recallUnlinked(t, h, "after held revocation failure")
		due, held := recallKept(t, h, "after held revocation failure")
		remoteSame(t, "held revocations remaining", len(held), 0)
		remoteSame(t, "due revocations", len(due), 2)
		owedLink, ok := due[grant]
		remoteSame(t, "link grant queued as due", ok, true)
		remoteSame(t, "link grant revocation URL", owedLink.URL, far.URL)
		owedDown, ok := due["down"]
		remoteSame(t, "failed held grant queued as due", ok, true)
		remoteSame(t, "failed held grant attempts", owedDown.Attempts, 1)
		if _, ok := due["fine"]; ok {
			t.Error("accepted held grant: expected forgotten, but found in due revocations")
		}
		h.runtime.revokeOwed(ctx)
		remoteSame(t, "send count for link grant after retry", sent(grant), 2)
		remoteSame(t, "send count for down after retry", sent("down"), 2)
		remoteSame(t, "send count for accepted held grant", sent("fine"), 1)
		if !recallOwes(t, h, "after owed retry") {
			t.Error("failed revocation down: expected still owed")
		}
	})
	t.Run("link revocation failure", func(t *testing.T) {
		far, sent := remoteRevokes(t)
		away := closedAddress(t)
		h := remoteSeated(t, away, room.LinkReady)
		ctx := t.Context()
		grant := h.linked(t).Grant
		recallHeld(t, h, h.member.ID, far.URL, "fine")
		recallGiven(t, h)
		remoteFine(t, "recalling seats", h.runtime.Recall(ctx, h.found.ID))
		remoteSame(t, "send count for accepted held grant", sent("fine"), 1)
		recallUnlinked(t, h, "after link revocation failure")
		due, held := recallKept(t, h, "after link revocation failure")
		remoteSame(t, "held revocations remaining", len(held), 0)
		remoteSame(t, "due revocations", len(due), 1)
		owed, ok := due[grant]
		remoteSame(t, "link grant queued as due", ok, true)
		remoteSame(t, "link grant revocation URL", owed.URL, away)
	})
	t.Run("locally hosted room keeps its seats", func(t *testing.T) {
		far, sent := remoteRevokes(t)
		h := remoteSeated(t, far.URL, room.LinkReady)
		ctx := t.Context()
		grant := h.linked(t).Grant
		recallHeld(t, h, h.member.ID, far.URL, "fine")
		err := h.runtime.Recall(ctx, h.found.ID)
		if err == nil || !strings.Contains(err.Error(), "is hosted locally") {
			t.Errorf("recalling locally hosted room: expected local-host error, got %v", err)
		}
		remoteSame(t, "send count for link grant", sent(grant), 0)
		remoteSame(t, "send count for held grant", sent("fine"), 0)
		remoteSame(t, "link grant unchanged", h.linked(t).Grant, grant)
		due, held := recallKept(t, h, "for locally hosted room")
		remoteSame(t, "due revocations", len(due), 0)
		_, ok := held["fine"]
		remoteSame(t, "held revocation preserved", ok, true)
	})
}
