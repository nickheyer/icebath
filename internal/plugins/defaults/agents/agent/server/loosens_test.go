package server

import (
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// TestLoosensRespectsPerSessionAndProfileModes covers X065 loosening cases for /approvals.
func TestLoosensRespectsPerSessionAndProfileModes(t *testing.T) {
	t.Setenv("ICEBATH_YOLO_MODE", "")

	t.Run("session overrides and off profile", func(t *testing.T) {
		rig := ledgered(t, false)
		rig.a.slash.Register(approvalsSlash{})
		ctx := t.Context()
		_ = rig.run(t)
		profile := rig.cfg.In("default")
		chats := rig.a.Chats()

		// Manual profile: smart --session is loosening, manual --session is not.
		if err := profile.Set(approvalsconfig.Mode, approvalsconfig.Manual); err != nil {
			t.Fatal(err)
		}
		if !chats.Loosens(ctx, rig.id, "/approvals smart --session") {
			t.Error("/approvals smart --session on manual session should be loosening")
		}
		if chats.Loosens(ctx, rig.id, "/approvals manual --session") {
			t.Error("/approvals manual --session should not be loosening")
		}

		// Manual session override on an off profile: off --session and --session toggle are both loosening.
		if err := profile.Set(approvalsconfig.Mode, approvalsconfig.Off); err != nil {
			t.Fatal(err)
		}
		if _, err := rig.a.approvals.SetSessionMode(profile, rig.id, approvalsconfig.Manual); err != nil {
			t.Fatal(err)
		}
		if !chats.Loosens(ctx, rig.id, "/approvals off --session") {
			t.Error("/approvals off --session while manual override active on off profile should be loosening")
		}
		if !chats.Loosens(ctx, rig.id, "/approvals --session") {
			t.Error("/approvals --session while manual override active on off profile should be loosening")
		}

		// Manual session override on a smart profile: default --session is loosening.
		if err := profile.Set(approvalsconfig.Mode, approvalsconfig.Smart); err != nil {
			t.Fatal(err)
		}
		if !chats.Loosens(ctx, rig.id, "/approvals default --session") {
			t.Error("/approvals default --session on manual session of smart profile should be loosening")
		}
	})

	t.Run("profile mode change judged against profile even when session started off", func(t *testing.T) {
		rig := ledgered(t, false)
		rig.a.slash.Register(approvalsSlash{})
		ctx := t.Context()
		r := rig.run(t)
		profile := rig.cfg.In("default")
		chats := rig.a.Chats()

		if err := profile.Set(approvalsconfig.Mode, approvalsconfig.Manual); err != nil {
			t.Fatal(err)
		}
		// Give the session its own starting approvals.mode=off override.
		if err := rig.a.keepOwn(ctx, r, map[string]any{approvalsconfig.Mode: approvalsconfig.Off}); err != nil {
			t.Fatal(err)
		}

		if !chats.Loosens(ctx, rig.id, "/approvals smart") {
			t.Fatal("Chats.Loosens(/approvals smart) = false on manual profile with session override off, want true")
		}
		const guardMsg = "held back sender"
		if _, err := rig.a.Approvals(tools.WithGuard(ctx, guardMsg), rig.id, "smart"); err == nil || !strings.Contains(err.Error(), guardMsg) {
			t.Fatalf("guarded Approvals(smart) = %v, want refusal %q", err, guardMsg)
		}
	})

	t.Run("plain default judged against DefaultMode", func(t *testing.T) {
		rig := ledgered(t, false)
		rig.a.slash.Register(approvalsSlash{})
		ctx := t.Context()
		_ = rig.run(t)
		profile := rig.cfg.In("default")
		chats := rig.a.Chats()

		if got := approvals.DefaultMode(profile); got != approvalsconfig.Smart {
			t.Fatalf("DefaultMode = %q, want %q", got, approvalsconfig.Smart)
		}

		// Profile manual -> default (smart) is loosening.
		if err := profile.Set(approvalsconfig.Mode, approvalsconfig.Manual); err != nil {
			t.Fatal(err)
		}
		if !chats.Loosens(ctx, rig.id, "/approvals default") {
			t.Error("/approvals default on manual profile should be loosening")
		}

		// Profile off -> default (smart) tightens, so not loosening.
		if err := profile.Set(approvalsconfig.Mode, approvalsconfig.Off); err != nil {
			t.Fatal(err)
		}
		if chats.Loosens(ctx, rig.id, "/approvals default") {
			t.Error("/approvals default on off profile should not be loosening")
		}
	})
}

// TestChatsTightenPerSessionModes covers X065 Tighten cases:
// clearing smart on a manual profile (Fewer), preserving manual on a smart profile,
// clearing off (Asks), and no-op under ICEBATH_YOLO_MODE.
func TestChatsTightenPerSessionModes(t *testing.T) {
	t.Run("clears smart on manual profile and reports Fewer", func(t *testing.T) {
		t.Setenv("ICEBATH_YOLO_MODE", "")
		rig := ledgered(t, false)
		ctx := t.Context()
		_ = rig.run(t)
		profile := rig.cfg.In("default")
		if err := profile.Set(approvalsconfig.Mode, approvalsconfig.Manual); err != nil {
			t.Fatal(err)
		}
		if _, err := rig.a.approvals.SetSessionMode(profile, rig.id, approvalsconfig.Smart); err != nil {
			t.Fatal(err)
		}

		put, err := rig.a.Chats().Tighten(ctx, rig.id)
		if err != nil {
			t.Fatal(err)
		}
		if !put.Fewer || put.Asks {
			t.Fatalf("Tighten = %+v, want Fewer=true Asks=false", put)
		}
		if got := rig.a.approvals.SessionMode(rig.id); got != "" {
			t.Fatalf("SessionMode after Tighten = %q, want empty", got)
		}
	})

	t.Run("leaves manual override on smart profile untouched", func(t *testing.T) {
		t.Setenv("ICEBATH_YOLO_MODE", "")
		rig := ledgered(t, false)
		ctx := t.Context()
		_ = rig.run(t)
		profile := rig.cfg.In("default")
		if err := profile.Set(approvalsconfig.Mode, approvalsconfig.Smart); err != nil {
			t.Fatal(err)
		}
		if _, err := rig.a.approvals.SetSessionMode(profile, rig.id, approvalsconfig.Manual); err != nil {
			t.Fatal(err)
		}

		put, err := rig.a.Chats().Tighten(ctx, rig.id)
		if err != nil {
			t.Fatal(err)
		}
		if put.Fewer || put.Asks {
			t.Fatalf("Tighten = %+v, want Fewer=false Asks=false", put)
		}
		if got := rig.a.approvals.SessionMode(rig.id); got != approvalsconfig.Manual {
			t.Fatalf("SessionMode after Tighten = %q, want manual preserved", got)
		}
	})

	t.Run("clears off override and reports Asks", func(t *testing.T) {
		t.Setenv("ICEBATH_YOLO_MODE", "")
		rig := ledgered(t, false)
		ctx := t.Context()
		_ = rig.run(t)
		profile := rig.cfg.In("default")
		if _, err := rig.a.approvals.Skip(profile, rig.id, true); err != nil {
			t.Fatal(err)
		}

		put, err := rig.a.Chats().Tighten(ctx, rig.id)
		if err != nil {
			t.Fatal(err)
		}
		if !put.Asks || put.Fewer {
			t.Fatalf("Tighten = %+v, want Asks=true Fewer=false", put)
		}
		if got := rig.a.approvals.SessionMode(rig.id); got != "" {
			t.Fatalf("SessionMode after Tighten = %q, want empty", got)
		}
	})

	t.Run("does nothing when launched with approvals off", func(t *testing.T) {
		t.Setenv("ICEBATH_YOLO_MODE", "1")
		rig := ledgered(t, false)
		ctx := t.Context()
		_ = rig.run(t)
		rig.a.approvals.SetYolo(rig.id, true)

		put, err := rig.a.Chats().Tighten(ctx, rig.id)
		if err != nil {
			t.Fatal(err)
		}
		if put.Asks || put.Fewer {
			t.Fatalf("Tighten under ICEBATH_YOLO_MODE=1 = %+v, want no changes", put)
		}
		if got := rig.a.approvals.SessionMode(rig.id); got != approvalsconfig.Off {
			t.Fatalf("SessionMode under ICEBATH_YOLO_MODE=1 = %q, want off preserved", got)
		}
	})
}
