package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Reasons the prompt store gives for what it found, and the refusal a write guard gives for a session the server runs.
const (
	missingGuidance = "Missing guidance for configured tools: Use tool-a with care."
	unreadableTools = "Saved tool list is missing or unreadable"
	serverRuns      = "The server runs this session for chat-a. Clone it to change it here."
	otherProcess    = "This session is running in another program. Clone it to continue here."
)

// prompted is an in-memory prompt store. A profile check finds damaged prompts in a and b and cannot check c; an apply for one named
// session clears it, except for any session in elsewhere, which another live process runs and is listed held. Every refresh and apply is
// recorded.
type prompted struct {
	sessions.Store
	t         *testing.T
	elsewhere []string
	applied   []string
	refreshed []string
}

func (p *prompted) Stores() map[string]sessions.Store { return map[string]sessions.Store{"sqlite": p} }

func (p *prompted) Resolve(_ context.Context, profile, ref string) (*sessionsv1.Session, error) {
	return &sessionsv1.Session{Id: ref, Profile: profile}, nil
}

func (p *prompted) Tip(context.Context, string) (string, error) { return "", sessions.ErrNotFound }

func (p *prompted) Lineage(context.Context, string) ([]string, error) { return nil, nil }

func (p *prompted) Bindings() authority.Bindings { return nil }

func (p *prompted) RefreshProfile(_ context.Context, profile string) (int64, int64, error) {
	p.refreshed = append(p.refreshed, profile)
	return 3, 7, nil
}

func (p *prompted) RepairPrompts(_ context.Context, request *sessionsv1.RepairPromptsRequest,
	_ func([]string) []string) (*sessionsv1.RepairPromptsResponse, error) {
	id := request.GetSessionId()
	switch {
	case id == "" && request.GetApply():
		p.t.Fatal("a profile-wide apply reached the store whole instead of one session at a time")
	case id == "":
		return &sessionsv1.RepairPromptsResponse{
			Findings: []*sessionsv1.PromptFinding{{Id: "a", PromptChars: 100, Reason: missingGuidance},
				{Id: "b", PromptChars: 200, Reason: missingGuidance}},
			Unverifiable: []*sessionsv1.PromptFinding{{Id: "c", PromptChars: 300, Reason: unreadableTools}},
		}, nil
	}
	out := &sessionsv1.RepairPromptsResponse{SessionId: id,
		Findings: []*sessionsv1.PromptFinding{{Id: id, PromptChars: 1, Reason: "No missing tool guidance was found"}}}
	if !request.GetApply() {
		return out, nil
	}
	p.applied = append(p.applied, id)
	if slices.Contains(p.elsewhere, id) {
		out.Held = append(out.Held, &sessionsv1.PromptFinding{Id: id, PromptChars: 1, Reason: otherProcess})
		return out, nil
	}
	out.Cleared = append(out.Cleared, id)
	return out, nil
}

// promptService creates a sessions service backed by store in the default profile, with a write guard refusing every session in refused
// the way the agent refuses a session the server runs for a chat app.
func promptService(t *testing.T, store *prompted, refused ...string) *service {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	host := sessions.New(cfg, nil)
	host.Register(store)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	host.Guarding(func(_ context.Context, id string) error {
		if slices.Contains(refused, id) {
			return connect.NewError(connect.CodeFailedPrecondition, serverRuns)
		}
		return nil
	})
	return &service{config: cfg, sessions: host, prompts: prompt.New()}
}

// A profile-wide apply repairs every session the guards allow and lists the refused one in held with the refusal, while findings keep
// the reason each session was found with and cleared has only what was repaired.
func TestRepairPromptsHoldsWhatTheGuardsRefuseAndRepairsTheRest(t *testing.T) {
	store := &prompted{t: t}
	srv := promptService(t, store, "b")
	out, err := srv.RepairPrompts(t.Context(), &sessionsv1.RepairPromptsRequest{Apply: true})
	if err != nil {
		t.Fatalf("a profile-wide apply with one held session returned %v, want the rest repaired", err)
	}
	findings := out.GetFindings()
	if len(findings) != 2 || findings[0].GetId() != "a" || findings[1].GetId() != "b" || findings[0].GetReason() != missingGuidance ||
		findings[1].GetReason() != missingGuidance {
		t.Fatalf("findings = %v, want a and b with %q", findings, missingGuidance)
	}
	if unverifiable := out.GetUnverifiable(); len(unverifiable) != 1 || unverifiable[0].GetReason() != unreadableTools {
		t.Fatalf("unverifiable = %v, want c with %q", unverifiable, unreadableTools)
	}
	if held := out.GetHeld(); len(held) != 1 || held[0].GetId() != "b" || held[0].GetReason() != serverRuns || held[0].GetPromptChars() != 200 {
		t.Fatalf("held = %v, want b with %q", held, serverRuns)
	}
	if !slices.Equal(out.GetCleared(), []string{"a"}) || !slices.Equal(store.applied, []string{"a"}) {
		t.Fatalf("cleared %v after applying %v, want only a", out.GetCleared(), store.applied)
	}
}

// A session another live process runs is listed held with the store's refusal beside those the guards refuse.
func TestRepairPromptsHoldsASessionAnotherProcessRuns(t *testing.T) {
	store := &prompted{t: t, elsewhere: []string{"a"}}
	srv := promptService(t, store, "b")
	out, err := srv.RepairPrompts(t.Context(), &sessionsv1.RepairPromptsRequest{Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	held := out.GetHeld()
	if len(held) != 2 || held[0].GetId() != "a" || held[0].GetReason() != otherProcess || held[1].GetId() != "b" || held[1].GetReason() != serverRuns {
		t.Fatalf("held = %v, want a refused by the store and b by the guard", held)
	}
	if len(out.GetCleared()) != 0 {
		t.Fatalf("cleared = %v, want none", out.GetCleared())
	}
}

// An apply for one named session that another live process runs is refused with the store's refusal, as the guards refuse one the server
// runs, rather than answering that nothing was cleared.
func TestRepairPromptsRefusesANamedSessionAnotherProcessRuns(t *testing.T) {
	store := &prompted{t: t, elsewhere: []string{"a"}}
	srv := promptService(t, store)
	_, err := srv.RepairPrompts(t.Context(), &sessionsv1.RepairPromptsRequest{SessionId: "a", Apply: true})
	refusal, ok := errors.AsType[*connect.Error](err)
	if !ok || refusal.Code() != connect.CodeFailedPrecondition || refusal.Message() != otherProcess {
		t.Fatalf("an apply for a session another process runs returned %v, want FailedPrecondition with %q", err, otherProcess)
	}
}

// A profile-wide refresh marks every session in the profile even while the guards refuse writes to each of them, because the profile
// epoch is not a write to any session.
func TestRefreshPromptsMarksTheProfileWhileSessionsAreHeld(t *testing.T) {
	store := &prompted{t: t}
	srv := promptService(t, store, "a", "b", "c")
	out, err := srv.RefreshPrompts(t.Context(), &sessionsv1.RefreshPromptsRequest{})
	if err != nil {
		t.Fatalf("a profile-wide refresh with held sessions returned %v, want the profile marked", err)
	}
	if out.GetSessions() != 3 || out.GetEpoch() != 7 || !slices.Equal(store.refreshed, []string{"default"}) {
		t.Fatalf("refresh = %v after marking %v, want 3 sessions at epoch 7 in default", out, store.refreshed)
	}
}
