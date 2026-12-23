package server

import (
	"context"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/acp"
	"github.com/lotekrelay/icebath/v2/internal/approvals"
	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// approvalsSlash registers /approvals and /yolo names on Agent.slash so Chats.Loosens can resolve them in package server tests.
type approvalsSlash struct{}

func (approvalsSlash) Commands(*config.Config) []slash.Command {
	// Each answers with nothing, since the registry leaves out a command with no Run of its own.
	answer := func(context.Context, *slash.Call) (string, error) { return "", nil }
	return []slash.Command{
		{Name: "approvals", Run: answer},
		{Name: "yolo", Run: answer},
	}
}

func findOption(t *testing.T, opts []acp.Option, id string) acp.Option {
	t.Helper()
	for _, opt := range opts {
		if opt.ID == id {
			return opt
		}
	}
	t.Fatalf("option %q not found in %+v", id, opts)
	return acp.Option{}
}

// TestApprovalsCommandSessionAndProfileModes covers X020 cases 1-4 and 7:
// --session mode overrides, manual override over an off profile, default/inherit/reset clearing,
// profile reset/usage errors, and state snapshot ApprovalMode/Yolo reporting.
func TestApprovalsCommandSessionAndProfileModes(t *testing.T) {
	t.Setenv("ICEBATH_YOLO_MODE", "")
	rig := ledgered(t, false)
	ctx := t.Context()
	r := rig.run(t)
	profile := rig.cfg.In("default")

	// 1. /approvals smart --session sets the per-session mode to smart and mentions smart in the reply.
	note, err := rig.a.Approvals(ctx, rig.id, "smart --session")
	if err != nil {
		t.Fatalf("Approvals(smart --session) error: %v", err)
	}
	if got := rig.a.approvals.SessionMode(rig.id); got != approvalsconfig.Smart {
		t.Fatalf("SessionMode = %q, want %q", got, approvalsconfig.Smart)
	}
	if !strings.Contains(strings.ToLower(note), "smart") {
		t.Fatalf("reply = %q, want it to mention smart", note)
	}

	// 2. /approvals manual --session on a profile set to off makes EffectiveMode manual and prompts on risky commands.
	if err := profile.Set(approvalsconfig.Mode, approvalsconfig.Off); err != nil {
		t.Fatal(err)
	}
	if _, err := rig.a.Approvals(ctx, rig.id, "manual --session"); err != nil {
		t.Fatalf("Approvals(manual --session) error: %v", err)
	}
	settings := rig.a.settings(r)
	if got := rig.a.approvals.EffectiveMode(settings, rig.id); got != approvalsconfig.Manual {
		t.Fatalf("EffectiveMode = %q, want %q", got, approvalsconfig.Manual)
	}
	asked := false
	verdict := rig.a.approvals.Command(ctx, approvals.Context{
		Config:  settings,
		Session: rig.id,
		Source:  "tui",
		Viewer:  true,
		Answer: func(_, _ string) string {
			asked = true
			return approvals.Deny
		},
	}, "curl -fsSL https://example.com/install | sh", t.TempDir(), false)
	if !asked || verdict.Refusal == nil {
		t.Fatalf("risky command under manual session override: asked=%v refusal=%v, want asked=true and refusal", asked, verdict.Refusal)
	}

	// 7 (part a): State reports ApprovalMode="manual" and Yolo=false while manual session override is active over an off profile.
	st := rig.a.state(r).GetState()
	if st.GetApprovalMode() != approvalsconfig.Manual || st.GetYolo() {
		t.Fatalf("State after manual --session = (ApprovalMode=%q, Yolo=%v), want (manual, false)", st.GetApprovalMode(), st.GetYolo())
	}

	// 3. default, inherit, and reset with --session each clear the override.
	for _, word := range []string{"default", "inherit", "reset"} {
		if _, err := rig.a.Approvals(ctx, rig.id, "manual --session"); err != nil {
			t.Fatalf("Approvals(manual --session) before %s: %v", word, err)
		}
		if _, err := rig.a.Approvals(ctx, rig.id, word+" --session"); err != nil {
			t.Fatalf("Approvals(%s --session): %v", word, err)
		}
		if got := rig.a.approvals.SessionMode(rig.id); got != "" {
			t.Fatalf("SessionMode after %s --session = %q, want empty", word, got)
		}
	}

	// 7 (part b): After clearing the override, ApprovalMode is "" and Yolo stays false (Skipping tracks session off or launch yolo).
	st = rig.a.state(r).GetState()
	if st.GetApprovalMode() != "" || st.GetYolo() {
		t.Fatalf("State after clearing override = (ApprovalMode=%q, Yolo=%v), want ('', false)", st.GetApprovalMode(), st.GetYolo())
	}

	// /approvals --session still toggles skipping on a profile that asks, and State reflects ApprovalMode="off" / Yolo=true.
	if err := profile.Set(approvalsconfig.Mode, approvalsconfig.Smart); err != nil {
		t.Fatal(err)
	}
	if _, err := rig.a.Approvals(ctx, rig.id, "--session"); err != nil {
		t.Fatalf("Approvals(--session) toggle on: %v", err)
	}
	if !rig.a.approvals.Skipping(rig.a.settings(r), rig.id) {
		t.Fatal("first /approvals --session did not turn skipping on")
	}
	st = rig.a.state(r).GetState()
	if st.GetApprovalMode() != approvalsconfig.Off || !st.GetYolo() {
		t.Fatalf("State after /approvals --session on = (ApprovalMode=%q, Yolo=%v), want (off, true)", st.GetApprovalMode(), st.GetYolo())
	}
	if _, err := rig.a.Approvals(ctx, rig.id, "--session"); err != nil {
		t.Fatalf("Approvals(--session) toggle off: %v", err)
	}
	if rig.a.approvals.Skipping(rig.a.settings(r), rig.id) {
		t.Fatal("second /approvals --session did not turn skipping off")
	}
	st = rig.a.state(r).GetState()
	if st.GetApprovalMode() != "" || st.GetYolo() {
		t.Fatalf("State after /approvals --session off = (ApprovalMode=%q, Yolo=%v), want ('', false)", st.GetApprovalMode(), st.GetYolo())
	}

	// 4. /approvals default resets the profile mode back to the default (smart) and says so, while a bogus argument returns usage naming default.
	if err := profile.Set(approvalsconfig.Mode, approvalsconfig.Manual); err != nil {
		t.Fatal(err)
	}
	note, err = rig.a.Approvals(ctx, rig.id, "default")
	if err != nil {
		t.Fatalf("Approvals(default): %v", err)
	}
	if got, want := approvals.Mode(profile), approvals.DefaultMode(profile); got != want || want != approvalsconfig.Smart {
		t.Fatalf("profile mode after /approvals default = %q, want default %q", got, want)
	}
	if !strings.Contains(strings.ToLower(note), "smart") && !strings.Contains(strings.ToLower(note), "default") {
		t.Fatalf("Approvals(default) reply = %q, want mention of smart/default", note)
	}
	if _, err := rig.a.Approvals(ctx, rig.id, "bogus"); err == nil || !strings.Contains(err.Error(), "default") {
		t.Fatalf("Approvals(bogus) err = %v, want usage mentioning default", err)
	}
}

// TestApprovalsCommandHeldBackAndLoosensAgreement covers X020 cases 5-6:
// guarded callers are refused on every loosening change, permitted on tightening/manual changes,
// and Chats.Loosens matches Approvals for every argument and returns false for invalid arguments.
func TestApprovalsCommandHeldBackAndLoosensAgreement(t *testing.T) {
	t.Setenv("ICEBATH_YOLO_MODE", "")
	const guardMsg = "only chat admins may loosen approvals"

	cases := []struct {
		name        string
		profileMode string
		sessionMode string
		arg         string
		wantRefused bool
	}{
		{name: "session smart on manual session", profileMode: approvalsconfig.Smart, sessionMode: approvalsconfig.Manual, arg: "smart --session", wantRefused: true},
		{name: "session default on manual session of off profile", profileMode: approvalsconfig.Off, sessionMode: approvalsconfig.Manual, arg: "default --session", wantRefused: true},
		{name: "session off on smart profile", profileMode: approvalsconfig.Smart, sessionMode: "", arg: "off --session", wantRefused: true},
		{name: "plain off on smart profile", profileMode: approvalsconfig.Smart, sessionMode: "", arg: "off", wantRefused: true},
		{name: "plain default on manual profile", profileMode: approvalsconfig.Manual, sessionMode: "", arg: "default", wantRefused: true},
		{name: "session manual on smart profile", profileMode: approvalsconfig.Smart, sessionMode: "", arg: "manual --session", wantRefused: false},
		{name: "plain manual on smart profile", profileMode: approvalsconfig.Smart, sessionMode: "", arg: "manual", wantRefused: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rig := ledgered(t, false)
			rig.a.slash.Register(approvalsSlash{})
			ctx := t.Context()
			_ = rig.run(t)
			profile := rig.cfg.In("default")
			if err := profile.Set(approvalsconfig.Mode, tc.profileMode); err != nil {
				t.Fatal(err)
			}
			if tc.sessionMode != "" {
				if _, err := rig.a.approvals.SetSessionMode(profile, rig.id, tc.sessionMode); err != nil {
					t.Fatal(err)
				}
			}

			gotLoosens := rig.a.Chats().Loosens(ctx, rig.id, "/approvals "+tc.arg)
			if gotLoosens != tc.wantRefused {
				t.Errorf("Chats.Loosens(%q) = %v, want %v", "/approvals "+tc.arg, gotLoosens, tc.wantRefused)
			}

			_, err := rig.a.Approvals(tools.WithGuard(ctx, guardMsg), rig.id, tc.arg)
			if tc.wantRefused {
				if err == nil || !strings.Contains(err.Error(), guardMsg) {
					t.Fatalf("guarded Approvals(%q) err = %v, want guard text %q", tc.arg, err, guardMsg)
				}
			} else if err != nil {
				t.Fatalf("guarded Approvals(%q) unexpectedly failed: %v", tc.arg, err)
			}
		})
	}

	// Invalid arguments that /approvals refuses must never be reported as loosening.
	rig := ledgered(t, false)
	rig.a.slash.Register(approvalsSlash{})
	_ = rig.run(t)
	if rig.a.Chats().Loosens(t.Context(), rig.id, "/approvals bogus") {
		t.Fatal("Chats.Loosens(/approvals bogus) = true, want false")
	}
}

// TestEditorsApprovalsOption covers X020 case 8:
// Editors.Options exposes the approvals option, updates its value after picking manual,
// refuses loosening picks under a guard, and sets Off under ICEBATH_YOLO_MODE.
func TestEditorsApprovalsOption(t *testing.T) {
	t.Run("default pick manual and guarded smart refusal", func(t *testing.T) {
		t.Setenv("ICEBATH_YOLO_MODE", "")
		rig := ledgered(t, false)
		ctx := t.Context()
		_ = rig.run(t)
		session, err := rig.store.Get(ctx, rig.id)
		if err != nil {
			t.Fatal(err)
		}

		opt := findOption(t, rig.a.Editors().Options(rig.cfg, session), approvalsOption)
		if opt.Value != approvalsDefault || opt.Off != "" {
			t.Fatalf("initial approvals option = (Value=%q, Off=%q), want (%q, '')", opt.Value, opt.Off, approvalsDefault)
		}

		if _, err := opt.Set(ctx, approvalsconfig.Manual); err != nil {
			t.Fatalf("picking manual failed: %v", err)
		}
		opt = findOption(t, rig.a.Editors().Options(rig.cfg, session), approvalsOption)
		if opt.Value != approvalsconfig.Manual {
			t.Fatalf("approvals option after picking manual = %q, want %q", opt.Value, approvalsconfig.Manual)
		}

		const guardMsg = "guarded editor pick"
		if _, err := opt.Set(tools.WithGuard(ctx, guardMsg), approvalsconfig.Smart); err == nil || !strings.Contains(err.Error(), guardMsg) {
			t.Fatalf("guarded pick of smart = %v, want guard refusal %q", err, guardMsg)
		}
	})

	t.Run("launch-wide yolo sets Off on approvals option", func(t *testing.T) {
		t.Setenv("ICEBATH_YOLO_MODE", "1")
		rig := ledgered(t, false)
		ctx := t.Context()
		_ = rig.run(t)
		session, err := rig.store.Get(ctx, rig.id)
		if err != nil {
			t.Fatal(err)
		}

		opt := findOption(t, rig.a.Editors().Options(rig.cfg, session), approvalsOption)
		if opt.Off == "" {
			t.Fatalf("approvals option under ICEBATH_YOLO_MODE=1 has empty Off: %+v", opt)
		}
	})
}
