package doctor

import (
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// Expected warning strings for pending grant revocations
const (
	owedText = "Remote room member grant revocations are still pending"
	owedFix  = "Keep icebath running. Each revocation retries until the member's icebath accepts it or the grant expires."
)

// Creates room doctor checks backed by a temporary rooms store.
func revokeChecks(t *testing.T) (checks, *config.Config) {
	t.Helper()
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	store := room.New(cfg, nil)
	t.Cleanup(func() { store.Close() })
	return checks{store: store}, cfg
}

// Runs the revocations check and fails the test on unexpected errors.
func revokesFound(t *testing.T, c checks, cfg *config.Config, what string) []doctor.Finding {
	t.Helper()
	found, err := c.revokes(t.Context(), cfg)
	if err != nil {
		t.Fatalf("checking pending revocations %s: %v", what, err)
	}
	return found
}

// Asserts that found contains the single expected pending-revocation warning.
func owedFound(t *testing.T, found []doctor.Finding, what string) {
	t.Helper()
	if len(found) != 1 {
		t.Fatalf("pending revocations %s: expected 1 finding, got %+v", what, found)
	}
	got := found[0]
	if got.Status != doctor.Warn || got.Key != "owed" || got.Text != owedText || got.Fix != owedFix || got.Repair != nil {
		t.Errorf("pending revocations %s: expected warning under key owed, got %+v", what, got)
	}
}

// Verifies that rooms.revokes is registered in the network area right after rooms.seats with local reachability.
func TestRevokesCheckIsListed(t *testing.T) {
	c, cfg := revokeChecks(t)
	listed := c.Checks(cfg)
	for i, check := range listed {
		if check.Name != "rooms.revokes" {
			continue
		}
		if check.Title != "Pending grant revocations" || check.Area != doctor.AreaNetwork || check.Order != 73 || check.Reach != doctor.Local ||
			check.Run == nil {
			t.Errorf("rooms.revokes metadata mismatch: got %+v", check)
		}
		if i == 0 || listed[i-1].Name != "rooms.seats" || listed[i-1].Order >= check.Order {
			t.Errorf("rooms.revokes should immediately follow rooms.seats, got %+v", listed)
		}
		return
	}
	t.Fatalf("expected rooms.revokes in checks, got %+v", listed)
}

// Verifies that revokes warns when owed or retained revocations exist and clears once they are resolved.
func TestOwedRevokesWarn(t *testing.T) {
	ctx := t.Context()
	c, cfg := revokeChecks(t)
	if found := revokesFound(t, c, cfg, "with nothing owed"); len(found) != 0 {
		t.Fatalf("pending revocations with nothing owed: expected empty, got %+v", found)
	}
	address := "https://far.example/p/bob"
	later := time.Now().Add(time.Hour)
	if err := c.store.OweRevoke(ctx, "gone-room", "bob", address, "owed-grant", later); err != nil {
		t.Fatalf("recording owed revoke: %v", err)
	}
	owedFound(t, revokesFound(t, c, cfg, "with an owed revoke"), "with an owed revoke")
	if err := c.store.SettleRevoke(ctx, "gone-room", "bob", room.GrantDigest("owed-grant"), time.Time{}); err != nil {
		t.Fatalf("settling owed revoke: %v", err)
	}
	if found := revokesFound(t, c, cfg, "after settling owed revoke"); len(found) != 0 {
		t.Fatalf("pending revocations after settling owed revoke: expected empty, got %+v", found)
	}
	bob := room.Member{ID: "bob", Handle: "bob", Peer: &room.Peer{Installation: "install:far", Profile: "bob", URL: address}}
	made, _, err := c.store.Create(ctx, room.Spec{ID: "near", Name: "Near", Members: []room.Member{bob}})
	if err != nil {
		t.Fatalf("creating room: %v", err)
	}
	if err := c.store.HoldRevoke(ctx, made.ID, "bob", address, "held-grant", later); err != nil {
		t.Fatalf("recording retained revoke: %v", err)
	}
	owedFound(t, revokesFound(t, c, cfg, "with a retained revoke for a live room"), "with a retained revoke for a live room")
	if err := c.store.SettleRevoke(ctx, made.ID, "bob", room.GrantDigest("held-grant"), time.Time{}); err != nil {
		t.Fatalf("clearing retained revoke: %v", err)
	}
	if found := revokesFound(t, c, cfg, "after clearing retained revoke"); len(found) != 0 {
		t.Fatalf("pending revocations after clearing retained revoke: expected empty, got %+v", found)
	}
}
