package doctor

import (
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// The words of the finding of a seat that still waits to be taken back
const (
	owedText = "Seats this icebath gave members of other icebaths still wait to be taken back"
	owedFix  = "Keep icebath running. Each one is sent again until its member's icebath takes it or its grant runs out."
)

// revokeChecks returns the checks of the rooms over a rooms file kept in a folder of the test, with the settings it is kept under
func revokeChecks(t *testing.T) (checks, *config.Config) {
	t.Helper()
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	store := room.New(cfg, nil)
	t.Cleanup(func() { store.Close() })
	return checks{store: store}, cfg
}

// revokesFound runs the check of the seats to take back and fails the test when the check itself fails
func revokesFound(t *testing.T, c checks, cfg *config.Config, what string) []doctor.Finding {
	t.Helper()
	found, err := c.revokes(t.Context(), cfg)
	if err != nil {
		t.Fatalf("checking the seats to take back %s: %v", what, err)
	}
	return found
}

// owedFound checks that the findings are the one warning of seats that still wait to be taken back
func owedFound(t *testing.T, found []doctor.Finding, what string) {
	t.Helper()
	if len(found) != 1 {
		t.Fatalf("the seats to take back %s: expected one finding, got %+v", what, found)
	}
	got := found[0]
	if got.Status != doctor.Warn || got.Key != "owed" || got.Text != owedText || got.Fix != owedFix || got.Repair != nil {
		t.Errorf("the seats to take back %s: expected the warning under the key owed, got %+v", what, got)
	}
}

// The check of the seats to take back is one of the rooms checks of the network, after the seats in rooms on other icebaths, and reads
// this computer only
func TestRevokesCheckIsListed(t *testing.T) {
	c, cfg := revokeChecks(t)
	listed := c.Checks(cfg)
	for i, check := range listed {
		if check.Name != "rooms.revokes" {
			continue
		}
		if check.Title != "Seats to take back" || check.Area != doctor.AreaNetwork || check.Order != 73 || check.Reach != doctor.Local ||
			check.Run == nil {
			t.Errorf("the check of the seats to take back: expected it titled, in the network area at 73 and local, got %+v", check)
		}
		if i == 0 || listed[i-1].Name != "rooms.seats" || listed[i-1].Order >= check.Order {
			t.Errorf("the check of the seats to take back: expected it right after rooms.seats, got the checks %+v", listed)
		}
		return
	}
	t.Fatalf("the rooms checks: expected rooms.revokes among them, got %+v", listed)
}

// A grant revoke this icebath owes the icebath of a member warns that seats still wait to be taken back, under the key owed, and so does
// one held for a room until it is disbanded. None finds nothing, before any was owed and once each was sent
func TestOwedRevokesWarn(t *testing.T) {
	ctx := t.Context()
	c, cfg := revokeChecks(t)
	if found := revokesFound(t, c, cfg, "with nothing owed"); len(found) != 0 {
		t.Fatalf("the seats to take back with nothing owed: expected nothing found, got %+v", found)
	}
	address := "https://far.example/p/bob"
	later := time.Now().Add(time.Hour)
	if err := c.store.OweRevoke(ctx, "gone-room", "bob", address, "owed-grant", later); err != nil {
		t.Fatalf("owing the revoke of a grant: %v", err)
	}
	owedFound(t, revokesFound(t, c, cfg, "with a revoke owed"), "with a revoke owed")
	if err := c.store.SettleRevoke(ctx, "gone-room", "bob", room.GrantDigest("owed-grant"), time.Time{}); err != nil {
		t.Fatalf("forgetting the revoke that landed: %v", err)
	}
	if found := revokesFound(t, c, cfg, "once the owed revoke landed"); len(found) != 0 {
		t.Fatalf("the seats to take back once the owed revoke landed: expected nothing found, got %+v", found)
	}
	bob := room.Member{ID: "bob", Handle: "bob", Peer: &room.Peer{Installation: "install:far", Profile: "bob", URL: address}}
	made, _, err := c.store.Create(ctx, room.Spec{ID: "near", Name: "Near", Members: []room.Member{bob}})
	if err != nil {
		t.Fatalf("making the room: %v", err)
	}
	if err := c.store.HoldRevoke(ctx, made.ID, "bob", address, "held-grant", later); err != nil {
		t.Fatalf("holding the revoke of a replaced grant: %v", err)
	}
	owedFound(t, revokesFound(t, c, cfg, "with a revoke held for a live room"), "with a revoke held for a live room")
	if err := c.store.SettleRevoke(ctx, made.ID, "bob", room.GrantDigest("held-grant"), time.Time{}); err != nil {
		t.Fatalf("forgetting the held revoke that landed: %v", err)
	}
	if found := revokesFound(t, c, cfg, "once the held revoke landed"); len(found) != 0 {
		t.Fatalf("the seats to take back once the held revoke landed: expected nothing found, got %+v", found)
	}
}
