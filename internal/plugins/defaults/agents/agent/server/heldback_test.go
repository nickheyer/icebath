package server

import (
	"os"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/tools"
)

// TestASenderWhoMayNotLowerAProtectionKeepsTheSessionsProtections verifies that the session-wide reductions heldBack guards are refused
// to a sender who may not lower a protection (tools.GuardOf) and leave the session as it was: turning approvals off with /yolo, moving the
// session to another profile with /profile, and adding a goal gate, which runs a shell command at every turn boundary; while turning
// approvals back on is refused to nobody, and the person at an icebath window reaches each of them.
func TestASenderWhoMayNotLowerAProtectionKeepsTheSessionsProtections(t *testing.T) {
	t.Setenv("ICEBATH_YOLO_MODE", "")
	rig := ledgered(t, false)
	ctx := t.Context()
	r := rig.run(t)
	if err := os.MkdirAll(rig.cfg.ProfileDir("work"), 0o700); err != nil {
		t.Fatal(err)
	}
	const why = "This session answers everyone in this chat, so a protection cannot be turned off for all of them from here."
	guarded := tools.WithGuard(ctx, why)
	if said, err := rig.a.Yolo(guarded, rig.id); err == nil || err.Error() != why {
		t.Errorf("/yolo from a sender who may not lower a protection = %q, %v, want it refused with the guard", said, err)
	}
	if rig.a.approvals.Skipping(rig.a.settings(r), rig.id) {
		t.Fatal("/yolo from a sender who may not lower a protection turned approvals off")
	}
	if said, err := rig.a.Profile(guarded, rig.id, "work"); err == nil || err.Error() != why {
		t.Errorf("/profile work from a sender who may not lower a protection = %q, %v, want it refused with the guard", said, err)
	}
	if session, err := rig.store.Get(ctx, rig.id); err != nil || session.GetProfile() != "default" {
		t.Fatalf("after a refused /profile work the session is on %q, %v, want default", session.GetProfile(), err)
	}
	if said, err := rig.a.addGate(guarded, r, "go test ./...", nil); err == nil || err.Error() != why {
		t.Errorf("a goal gate from a sender who may not lower a protection = %q, %v, want it refused with the guard", said, err)
	}
	if said, err := rig.a.Yolo(ctx, rig.id); err != nil || !rig.a.approvals.Skipping(rig.a.settings(r), rig.id) {
		t.Fatalf("/yolo at an icebath window = %q, %v, want approvals off", said, err)
	}
	if said, err := rig.a.Yolo(guarded, rig.id); err != nil || rig.a.approvals.Skipping(rig.a.settings(r), rig.id) {
		t.Errorf("/yolo turning approvals back on from a sender who may not lower a protection = %q, %v, want approvals on", said, err)
	}
	if said, err := rig.a.addGate(ctx, r, "go test ./...", nil); err != nil && strings.Contains(err.Error(), why) {
		t.Errorf("a goal gate at an icebath window = %q, %v, want it past the guard", said, err)
	}
	if said, err := rig.a.Profile(ctx, rig.id, "work"); err != nil {
		t.Errorf("/profile work at an icebath window = %q, %v, want the session moved", said, err)
	}
	if session, err := rig.store.Get(ctx, rig.id); err != nil || session.GetProfile() != "work" {
		t.Errorf("after /profile work at an icebath window the session is on %q, %v, want work", session.GetProfile(), err)
	}
}
