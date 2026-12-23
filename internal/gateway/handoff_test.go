package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	processes "github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Handed-off sessions take the home chat's key so peer lookup resolves them after route eviction or chat switch.
func TestHandedSessionsAreFoundByTheirChat(t *testing.T) {
	g, link, _, _, cfg := routed(t)
	store, _ := g.store(cfg)
	desk, err := store.Create(g.ctx, &sessionsv1.Session{Profile: "default", Source: "tui", Directory: t.TempDir(), Title: "Desk work"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Own(g.ctx, desk.GetId()); err != nil {
		t.Fatal(err)
	}
	if err := store.Append(g.ctx, desk.GetId(), &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "start"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "Half done."}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(gatewayconfig.Home("testapp"), "u1"); err != nil {
		t.Fatal(err)
	}
	direct := Chat{ID: "u1", Kind: Direct}
	home := talk(t, g, link, wrote(direct, "u1", "the chat before"))
	if _, err := g.Handoff(g.ctx, cfg, desk.GetId(), "testapp"); err != nil {
		t.Fatal(err)
	}
	g.handed(g.ctx, link)
	key := g.key(link, direct, Person{ID: "u1"})
	g.mu.Lock()
	delete(g.routes, key)
	g.mu.Unlock()
	if got := talk(t, g, link, wrote(direct, "u1", "next step")); got != desk.GetId() || got == home {
		t.Fatalf("home chat resumed %s, want handed-off session %s", got, desk.GetId())
	}
	session, err := store.Get(g.ctx, desk.GetId())
	if err != nil || session.GetPeer().GetSessionKey() != key || session.GetPeer().GetUserId() != "u1" || session.GetSurface() != "testapp" {
		t.Fatalf("handed-off session has peer %+v on %s, err=%v", session.GetPeer(), session.GetSurface(), err)
	}
}

// Subagent sessions adopted by handoff are marked ChatAdoptedKey idempotently, while regular sessions are untouched.
func TestTaskSessionsBecomeTheChatsOwn(t *testing.T) {
	g, _, _, _, cfg := routed(t)
	store, _ := g.store(cfg)
	parent, err := store.Create(g.ctx, &sessionsv1.Session{Profile: "default", Source: "tui", Directory: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	child, err := store.Create(g.ctx, &sessionsv1.Session{Profile: "default", Source: "tui", Directory: t.TempDir(),
		Relation: sessions.RelationSubagent, ParentId: parent.GetId()})
	if err != nil {
		t.Fatal(err)
	}
	settings := func(id string) map[string]any {
		t.Helper()
		session, err := store.Get(g.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		if text := session.GetModelConfig(); text != "" {
			if err := json.Unmarshal([]byte(text), &out); err != nil {
				t.Fatalf("invalid model_config on %s (%q): %v", id, text, err)
			}
		}
		return out
	}
	for range 2 {
		for _, id := range []string{parent.GetId(), child.GetId()} {
			session, err := store.Get(g.ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if err := chatOwned(g.ctx, store, session); err != nil {
				t.Fatal(err)
			}
		}
		if marked := settings(child.GetId()); marked[sessions.ChatAdoptedKey] != true || len(marked) != 1 {
			t.Fatalf("unexpected subagent model_config: %v", marked)
		}
		if plain := settings(parent.GetId()); plain[sessions.ChatAdoptedKey] != nil {
			t.Fatalf("non-subagent session unexpectedly marked: %v", plain)
		}
	}
}

// deskSession creates a local TUI session with one exchange and sets u1 as testapp's home chat.
func deskSession(t *testing.T, g *Gateway, cfg *config.Config, title string) string {
	t.Helper()
	store, err := g.store(cfg)
	if err != nil {
		t.Fatal(err)
	}
	desk, err := store.Create(g.ctx, &sessionsv1.Session{Profile: "default", Source: "tui", Directory: t.TempDir(), Title: title})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Own(g.ctx, desk.GetId()); err != nil {
		t.Fatal(err)
	}
	if err := store.Append(g.ctx, desk.GetId(), &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "start"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "Half done."}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(gatewayconfig.Home("testapp"), "u1"); err != nil {
		t.Fatal(err)
	}
	return desk.GetId()
}

// movingState asserts that the stored handoff state for session matches want.
func movingState(t *testing.T, store sessions.Store, session string, want *authority.HandoffState) {
	t.Helper()
	got := store.Coordination().Handoff(t.Context(), session)
	if (got == nil) != (want == nil) || got != nil && *got != *want {
		t.Fatalf("handoff state for %s = %+v, want %+v", session, got, want)
	}
}

// stoppedClaimer claims pending testapp handoffs in another process handle and then closes it to simulate a crash.
func stoppedClaimer(t *testing.T, cfg *config.Config) []string {
	t.Helper()
	other := config.New(cfg.Dir())
	host := sessions.New(other, nil)
	self, err := processes.Join(cfg.Dir(), processes.Process{Purpose: processes.AsEmbedded})
	if err != nil {
		t.Fatal(err)
	}
	host.Running(self)
	sqliteconfig.Register(other)
	sqlitesessions.Register(&host.Registry, other)
	t.Cleanup(func() {
		self.Close()
		host.Close()
		other.Close()
	})
	if err := other.Load(); err != nil {
		t.Fatal(err)
	}
	if err := other.Use("default"); err != nil {
		t.Fatal(err)
	}
	store, err := host.Of(other)
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := store.Coordination().ClaimHandoffs(t.Context(), "default", "testapp")
	if err != nil {
		t.Fatal(err)
	}
	if err := self.Close(); err != nil {
		t.Fatal(err)
	}
	return claimed
}

// Pending unclaimed handoffs to another app can be replaced, duplicate requests stay idempotent, and running handoffs reject changes.
func TestHandoffMovesOnceAtATime(t *testing.T) {
	g, _, _, _, cfg := routed(t)
	store, _ := g.store(cfg)
	coordination := store.Coordination()
	desk := deskSession(t, g, cfg, "Desk work")
	if requested, err := coordination.RequestHandoff(g.ctx, desk, "otherapp", false); err != nil || !requested {
		t.Fatalf("initial RequestHandoff failed: %v, %v", requested, err)
	}
	for range 2 {
		if said, err := g.Handoff(g.ctx, cfg, desk, "testapp"); err != nil || !strings.HasPrefix(said, "Moved to Test App.") {
			t.Fatalf("handoff returned %q, %v", said, err)
		}
		movingState(t, store, desk, &authority.HandoffState{State: authority.HandoffPending, Platform: "testapp"})
	}
	if claimed, err := coordination.ClaimHandoff(g.ctx, desk); err != nil || !claimed {
		t.Fatalf("ClaimHandoff = %v, %v", claimed, err)
	}
	if said, err := g.Handoff(g.ctx, cfg, desk, "testapp"); err == nil || !strings.Contains(err.Error(), "moving to Test App right now") {
		t.Fatalf("expected active-handoff rejection, got %q, %v", said, err)
	}
	movingState(t, store, desk, &authority.HandoffState{State: authority.HandoffRunning, Platform: "testapp"})
}

// Active session work blocks handoff requests, while concurrent work delays claimed handoffs up to handoffWait before failing.
func TestHandoffWaitsForTheWorkInTheSession(t *testing.T) {
	g, link, _, conn, cfg := routed(t)
	store, _ := g.store(cfg)
	coordination := store.Coordination()
	desk := deskSession(t, g, cfg, "Desk work")
	summarizing := func(on bool) {
		t.Helper()
		if !on {
			if err := coordination.ReleaseCompressionLock(g.ctx, desk, "summary"); err != nil {
				t.Fatal(err)
			}
			return
		}
		if held, err := coordination.TryCompressionLock(g.ctx, desk, "summary", time.Minute); err != nil || !held {
			t.Fatalf("TryCompressionLock = %v, %v", held, err)
		}
	}
	summarizing(true)
	if said, err := g.Handoff(g.ctx, cfg, desk, "testapp"); err == nil || err.Error() != handoffBusy {
		t.Fatalf("expected busy rejection, got %q, %v", said, err)
	}
	movingState(t, store, desk, nil)
	summarizing(false)
	if _, err := g.Handoff(g.ctx, cfg, desk, "testapp"); err != nil {
		t.Fatal(err)
	}
	summarizing(true)
	g.handed(g.ctx, link)
	movingState(t, store, desk, &authority.HandoffState{State: authority.HandoffPending, Platform: "testapp"})
	if told := conn.last(); strings.Contains(told, "This chat continues") {
		t.Fatalf("home chat adopted busy session unexpectedly: %q", told)
	}
	link.mu.Lock()
	link.awaited[desk] = time.Now().Add(-handoffWait)
	link.mu.Unlock()
	g.handed(g.ctx, link)
	movingState(t, store, desk, &authority.HandoffState{State: authority.HandoffFailed, Platform: "testapp", Error: handoffBusy})
	summarizing(false)
	if _, err := g.Handoff(g.ctx, cfg, desk, "testapp"); err != nil {
		t.Fatal(err)
	}
	g.handed(g.ctx, link)
	movingState(t, store, desk, &authority.HandoffState{State: authority.HandoffCompleted, Platform: "testapp"})
	if told := conn.last(); !strings.HasPrefix(told, "u1 This chat continues Desk work, moved here from icebath.") {
		t.Fatalf("unexpected home chat message: %q", told)
	}
}

// A handoff interrupted by context cancellation returns to pending and completes on the next poll.
func TestHandoffCutShortByAStopWaitsAgain(t *testing.T) {
	g, link, _, conn, cfg := routed(t)
	store, _ := g.store(cfg)
	desk := deskSession(t, g, cfg, "Desk work")
	if _, err := g.Handoff(g.ctx, cfg, desk, "testapp"); err != nil {
		t.Fatal(err)
	}
	if claimed, err := store.Coordination().ClaimHandoffs(g.ctx, "default", "testapp"); err != nil || len(claimed) != 1 || claimed[0] != desk {
		t.Fatalf("ClaimHandoffs = %v, %v", claimed, err)
	}
	stopping, stop := context.WithCancel(g.ctx)
	stop()
	g.takeOver(stopping, link, store, desk)
	movingState(t, store, desk, &authority.HandoffState{State: authority.HandoffPending, Platform: "testapp"})
	if told := conn.last(); strings.Contains(told, "This chat continues") {
		t.Fatalf("home chat adopted cancelled handoff unexpectedly: %q", told)
	}
	g.handed(g.ctx, link)
	movingState(t, store, desk, &authority.HandoffState{State: authority.HandoffCompleted, Platform: "testapp"})
}

// Handoffs claimed by stopped processes are reclaimed on reconnect: unrouted sessions requeue, and partially routed sessions fail cleanly.
func TestHandoffsOfAStoppedIcebathAreSettled(t *testing.T) {
	g, link, _, conn, cfg := routed(t)
	store, _ := g.store(cfg)
	unsent, routedAway := deskSession(t, g, cfg, "Desk work"), deskSession(t, g, cfg, "Other work")
	for _, id := range []string{unsent, routedAway} {
		if _, err := g.Handoff(g.ctx, cfg, id, "testapp"); err != nil {
			t.Fatal(err)
		}
		// Release local ownership so the simulated stopped process can claim them.
		if err := store.Disown(g.ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if claimed := stoppedClaimer(t, cfg); len(claimed) != 2 {
		t.Fatalf("stopped process claimed %v, want 2 sessions", claimed)
	}
	entry := `{"session_id": "` + routedAway + `"}`
	if err := store.SetRoute(g.ctx, "otherapp", sessions.ChatKey("default", "otherapp", "c9"), entry); err != nil {
		t.Fatal(err)
	}
	link.mu.Lock()
	link.reclaimed = time.Time{}
	link.mu.Unlock()
	g.handed(g.ctx, link)
	movingState(t, store, unsent, &authority.HandoffState{State: authority.HandoffCompleted, Platform: "testapp"})
	if told := conn.last(); !strings.HasPrefix(told, "u1 This chat continues Desk work, moved here from icebath.") {
		t.Fatalf("unexpected home chat message: %q", told)
	}
	failure := "The icebath process moving this session to Test App stopped mid-handoff. Check the home chat there, and if it is not there, " +
		"run /handoff testapp again."
	movingState(t, store, routedAway, &authority.HandoffState{State: authority.HandoffFailed, Platform: "testapp", Error: failure})
}

// Verify handoffRefusal error translation and handoffWaits retry classification.
func TestHandoffRefusalsAndWaits(t *testing.T) {
	busy := &fault.HandoffUnsettled{Reason: fault.ReasonSessionBusy}
	cut := &fault.HandoffUnsettled{Reason: fault.ReasonUnknownExecution}
	for err, want := range map[error]string{busy: handoffBusy, fmt.Errorf("asked: %w", busy): handoffBusy, cut: handoffCutOff} {
		if got := handoffRefusal(err); got.Error() != want {
			t.Errorf("handoffRefusal(%v) = %q, want %q", err, got, want)
		}
	}
	other := errors.New("The chat app refused the thread.")
	if got := handoffRefusal(other); got != other {
		t.Errorf("handoffRefusal changed %v to %v", other, got)
	}
	crowded := fault.Contention("The session database is busy.", nil)
	for err, want := range map[error]bool{
		&sessions.Elsewhere{Session: "s"}: true,
		busy:                              true,
		fmt.Errorf("asked: %w", busy):     true,
		crowded:                           true,
		cut:                               false,
		other:                             false,
	} {
		if got := handoffWaits(err); got != want {
			t.Errorf("handoffWaits(%v) = %v, want %v", err, got, want)
		}
	}
}
