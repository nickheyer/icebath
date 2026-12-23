package server

import (
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/botdesktop"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/delegation"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/models"
	modelsconfig "github.com/lotekrelay/icebath/v2/internal/models/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/lotekrelay/icebath/v2/internal/projects"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/trajectories"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// newWaitRig builds an isolated Agent with its own running process key over dir.
// When sessionID is empty it initializes the default profile and creates a new session.
// Otherwise it reopens the existing profile and session as a restarted process.
// Calling rig.shut closes the agent, process registration, session host, and config so a subsequent process can take over cleanly.
func newWaitRig(t *testing.T, dir, sessionID string) *ledgerRig {
	t.Helper()
	cfg := config.New(dir)
	host := sessions.New(cfg, nil)
	self, err := running.Join(dir, running.Process{Purpose: running.AsEmbedded})
	if err != nil {
		t.Fatal(err)
	}
	host.Running(self)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&host.Registry, cfg)
	rig := &ledgerRig{cfg: cfg, wire: &scripted{reply: "ok", arrived: make(chan string, 256)}, id: sessionID}
	providers := provider.New(cfg)
	providers.Register(ledgerSpecs{})
	creds := credentials.New()
	creds.Register(credentials.Keyed{Provider: "acme"})
	wires := transport.New(cfg)
	wires.Register(rig.wire)
	toolset := tools.New(cfg, nil)
	agentconfig.Register(cfg, providers.Options, func(*config.Config) func() []config.Option { return func() []config.Option { return nil } }, providers.Kept, nil)
	catalog := models.New(cfg, &providers.Registry)
	helpers := auxiliary.New(cfg, &providers.Registry, catalog, nil)
	checks := new(approvals.Registry)
	approvals.New(cfg, helpers, nil).Register(checks)
	rig.a = Register(&server.New(cfg).Registry, cfg, &providers.Registry, &wires.Registry, &creds.Registry, &catalog.Registry, &toolset.Registry,
		&host.Registry, &slash.New().Registry, &helpers.Registry, &prompt.New().Registry, checks, new(web.Registry), new(skills.Registry),
		&contexts.New(cfg, &toolset.Registry).Registry, new(terminal.Registry), new(worktrees.Registry), new(delegation.Registry),
		new(botdesktop.Registry), new(hooks.Registry), new(projects.Registry), new(trajectories.Registry))
	rig.shut = sync.OnceFunc(func() {
		rig.a.Close()
		host.Close()
		self.Close()
		cfg.Close()
	})
	t.Cleanup(rig.shut)
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if sessionID != "" {
		if err := cfg.Load(); err != nil {
			t.Fatal(err)
		}
	}
	if sessionID == "" {
		if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
			t.Fatal(err)
		}
		settings := cfg.In("default")
		if _, err := providers.Add(settings, "acme", "", "", ""); err != nil {
			t.Fatal(err)
		}
		if _, err := providers.Connect(settings, "acme", "", "", "", map[string]any{providerconfig.APIKeyField: "key-default"}); err != nil {
			t.Fatal(err)
		}
		if err := settings.Set(providerconfig.Key+".acme."+providerconfig.DefaultModel, "a1"); err != nil {
			t.Fatal(err)
		}
		if err := settings.Set(modelsconfig.Overrides, map[string]any{"acme": map[string]any{modelsconfig.EveryModel: map[string]any{
			modelsconfig.OverrideContext: 128000}}}); err != nil {
			t.Fatal(err)
		}
		for _, mode := range []string{agentconfig.BusyInputMode, agentconfig.BusyChatMode} {
			if err := settings.Set(mode, agentconfig.BusyQueue); err != nil {
				t.Fatal(err)
			}
		}
	}
	store, err := host.Current()
	if err != nil {
		t.Fatal(err)
	}
	if sessionID == "" {
		session, err := store.Create(t.Context(), &sessionsv1.Session{Directory: dir, Profile: "default", Source: "testapp"})
		if err != nil {
			t.Fatal(err)
		}
		rig.id = session.GetId()
	}
	rig.store = store
	return rig
}

// readWaits reads persisted armed waits for profile from disk, returning nil when the file does not exist.
func readWaits(t *testing.T, a *Agent, profile string) []armedWait {
	t.Helper()
	raw, err := os.ReadFile(a.waitsPath(profile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var waits []armedWait
	if err := json.Unmarshal(raw, &waits); err != nil {
		t.Fatal(err)
	}
	return waits
}

// persistWait writes w into the profile's account-waits.json file, replacing any existing wait for the same session.
func persistWait(a *Agent, w armedWait) {
	a.storeWaits(w.Profile, func(waits []armedWait) []armedWait {
		return append(slices.DeleteFunc(waits, func(kept armedWait) bool { return kept.Session == w.Session }), w)
	})
}

// waitIdle blocks until the run finishes its active turn or the test deadline expires.
func waitIdle(t *testing.T, r *run) {
	t.Helper()
	select {
	case <-r.idled():
	case <-time.After(within):
		t.Fatal("run never became idle")
	}
}

// waitNoWaits polls until no armed waits remain for session in memory or on disk.
func waitNoWaits(t *testing.T, a *Agent, profile, session string) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if !a.waits.armed(session) {
			has := slices.ContainsFunc(readWaits(t, a, profile), func(w armedWait) bool { return w.Session == session })
			if !has {
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("armed wait for session %s was never cleared (armed=%t, stored=%v)", session, a.waits.armed(session), readWaits(t, a, profile))
}

// TestAccountWaitDroppedAfterSuccessfulTurn verifies that a successful turn cancels an armed wait immediately
// and that a timer firing after a session moves on does not trigger an unwanted retry.
func TestAccountWaitDroppedAfterSuccessfulTurn(t *testing.T) {
	t.Run("cancelled at end of successful turn", func(t *testing.T) {
		g := ledgered(t, false)
		r := g.run(t)

		// Arm a wait ahead of a turn that succeeds through work.
		w := armedWait{Session: g.id, Profile: "default", Provider: "acme", At: time.Now().Add(time.Hour), Owner: g.a.processKey()}
		persistWait(g.a, w)
		g.a.arm(w)
		if !g.a.waits.armed(g.id) {
			t.Fatal("wait should be armed before turn")
		}

		if err := g.a.Send(t.Context(), g.id, "hello"); err != nil {
			t.Fatal(err)
		}
		g.wire.next(t)
		waitIdle(t, r)

		if g.a.waits.armed(g.id) {
			t.Fatal("wait stayed armed after successful turn")
		}
		if stored := readWaits(t, g.a, "default"); len(stored) != 0 {
			t.Fatalf("stored waits after successful turn = %v, want empty", stored)
		}
		if g.wire.count() != 1 {
			t.Fatalf("provider calls = %d, want 1", g.wire.count())
		}
	})

	t.Run("timer drops wait when run is no longer failed", func(t *testing.T) {
		g := ledgered(t, false)
		r := g.run(t)

		if err := g.a.Send(t.Context(), g.id, "first"); err != nil {
			t.Fatal(err)
		}
		g.wire.next(t)
		waitIdle(t, r)

		beforeMsgs, err := g.store.Messages(t.Context(), g.id, sessions.Model)
		if err != nil {
			t.Fatal(err)
		}

		// Arm a wait firing immediately on a run that is not failed.
		w := armedWait{
			Session:  g.id,
			Profile:  "default",
			Provider: "acme",
			At:       time.Now().Add(-2 * time.Second),
			Owner:    g.a.processKey(),
			Message:  g.a.lastSent(r),
		}
		persistWait(g.a, w)
		g.a.arm(w)
		waitNoWaits(t, g.a, "default", g.id)

		if g.wire.count() != 1 {
			t.Fatalf("provider calls = %d, want 1 (no retry)", g.wire.count())
		}
		afterMsgs, err := g.store.Messages(t.Context(), g.id, sessions.Model)
		if err != nil {
			t.Fatal(err)
		}
		if len(afterMsgs) != len(beforeMsgs) {
			t.Fatalf("message count = %d, want %d", len(afterMsgs), len(beforeMsgs))
		}
	})
}

// TestAccountWaitRetriesWhenFailedAndHeldOnProvider verifies that a timer retries when the run is still failed
// and held on the wait's provider.
func TestAccountWaitRetriesWhenFailedAndHeldOnProvider(t *testing.T) {
	g := ledgered(t, false)
	r := g.run(t)

	g.wire.answer("", errors.New("rate limit reached"), false)
	if err := g.a.Send(t.Context(), g.id, "please retry me"); err != nil {
		t.Fatal(err)
	}
	g.wire.next(t)
	waitIdle(t, r)

	r.mu.Lock()
	r.failed = true
	r.heldOn = "acme"
	r.mu.Unlock()

	g.wire.answer("recovered", nil, false)
	w := armedWait{
		Session:  g.id,
		Profile:  "default",
		Provider: "acme",
		At:       time.Now().Add(-2 * time.Second),
		Owner:    g.a.processKey(),
		Message:  g.a.lastSent(r),
	}
	persistWait(g.a, w)
	g.a.arm(w)

	if got := g.wire.next(t); !strings.HasPrefix(got, "please retry me") {
		t.Fatalf("retried message = %q, want prefix %q", got, "please retry me")
	}
	waitIdle(t, r)
	waitNoWaits(t, g.a, "default", g.id)
}

// TestAccountWaitAdoptedAcrossRestart verifies restart adoption behavior for unanswered, superseded, and answered messages.
func TestAccountWaitAdoptedAcrossRestart(t *testing.T) {
	t.Run("retries unanswered message after restart", func(t *testing.T) {
		dir := t.TempDir()
		g1 := newWaitRig(t, dir, "")
		r1 := g1.run(t)

		g1.wire.answer("", errors.New("account exhausted"), false)
		if err := g1.a.Send(t.Context(), g1.id, "retry after restart"); err != nil {
			t.Fatal(err)
		}
		g1.wire.next(t)
		waitIdle(t, r1)

		uid := g1.a.lastSent(r1)
		if uid == "" {
			t.Fatal("expected lastSent message UID")
		}
		persistWait(g1.a, armedWait{
			Session:  g1.id,
			Profile:  "default",
			Provider: "acme",
			At:       time.Now().Add(-2 * time.Second),
			Owner:    g1.a.processKey(),
			Message:  uid,
		})
		sessionID := g1.id
		g1.shut()

		g2 := newWaitRig(t, dir, sessionID)
		r2 := g2.run(t)
		if got := g2.wire.next(t); !strings.HasPrefix(got, "retry after restart") {
			t.Fatalf("retried message after restart = %q, want prefix %q", got, "retry after restart")
		}
		waitIdle(t, r2)
		waitNoWaits(t, g2.a, "default", sessionID)
	})

	t.Run("drops wait when newer user message exists after restart", func(t *testing.T) {
		dir := t.TempDir()
		g1 := newWaitRig(t, dir, "")
		r1 := g1.run(t)

		g1.wire.answer("", errors.New("account exhausted"), false)
		if err := g1.a.Send(t.Context(), g1.id, "old ask"); err != nil {
			t.Fatal(err)
		}
		g1.wire.next(t)
		waitIdle(t, r1)

		uid := g1.a.lastSent(r1)
		persistWait(g1.a, armedWait{
			Session:  g1.id,
			Profile:  "default",
			Provider: "acme",
			At:       time.Now().Add(-2 * time.Second),
			Owner:    g1.a.processKey(),
			Message:  uid,
		})
		if err := g1.store.Append(t.Context(), g1.id, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "newer ask"}); err != nil {
			t.Fatal(err)
		}
		sessionID := g1.id
		g1.shut()

		g2 := newWaitRig(t, dir, sessionID)
		_ = g2.run(t)
		waitNoWaits(t, g2.a, "default", sessionID)
		if g2.wire.count() != 0 {
			t.Fatalf("provider calls = %d, want 0", g2.wire.count())
		}
	})

	t.Run("drops wait when assistant reply completed before restart", func(t *testing.T) {
		dir := t.TempDir()
		g1 := newWaitRig(t, dir, "")
		r1 := g1.run(t)

		if err := g1.a.Send(t.Context(), g1.id, "already answered"); err != nil {
			t.Fatal(err)
		}
		g1.wire.next(t)
		waitIdle(t, r1)

		uid := g1.a.lastSent(r1)
		persistWait(g1.a, armedWait{
			Session:  g1.id,
			Profile:  "default",
			Provider: "acme",
			At:       time.Now().Add(-2 * time.Second),
			Owner:    g1.a.processKey(),
			Message:  uid,
		})
		sessionID := g1.id
		g1.shut()

		g2 := newWaitRig(t, dir, sessionID)
		_ = g2.run(t)
		waitNoWaits(t, g2.a, "default", sessionID)
		if g2.wire.count() != 0 {
			t.Fatalf("provider calls = %d, want 0", g2.wire.count())
		}
	})
}

// TestSetAccountRetryCancelsArmedWait verifies SetAccount with retry=true cancels the armed wait and runs one retry.
func TestSetAccountRetryCancelsArmedWait(t *testing.T) {
	g := ledgered(t, false)
	r := g.run(t)

	g.wire.answer("", errors.New("rate limit reached"), false)
	if err := g.a.Send(t.Context(), g.id, "retry via account"); err != nil {
		t.Fatal(err)
	}
	g.wire.next(t)
	waitIdle(t, r)

	w := armedWait{
		Session:  g.id,
		Profile:  "default",
		Provider: "acme",
		At:       time.Now().Add(time.Hour),
		Owner:    g.a.processKey(),
		Message:  g.a.lastSent(r),
	}
	persistWait(g.a, w)
	g.a.arm(w)

	g.wire.answer("retried reply", nil, false)
	resp, err := g.a.SetAccount(t.Context(), g.id, "acme", "", "", true, false)
	if err != nil {
		t.Fatal(err)
	}
	if !resp.GetRetried() {
		t.Fatal("SetAccount Retried = false, want true")
	}
	if g.a.waits.armed(g.id) {
		t.Fatal("wait stayed armed after SetAccount retry")
	}
	if stored := readWaits(t, g.a, "default"); len(stored) != 0 {
		t.Fatalf("stored waits after SetAccount retry = %v, want empty", stored)
	}
	if got := g.wire.next(t); !strings.HasPrefix(got, "retry via account") {
		t.Fatalf("retried message = %q, want prefix %q", got, "retry via account")
	}
	waitIdle(t, r)
	if g.wire.count() != 2 {
		t.Fatalf("provider calls = %d, want 2 (initial + one retry)", g.wire.count())
	}
}

// TestAccountWaitDroppedAfterStoppedOrOtherProviderTurn verifies that stopped turns and failures on another provider
// do not trigger an unintended retry even when lastSent still matches the armed wait's Message UID.
func TestAccountWaitDroppedAfterStoppedOrOtherProviderTurn(t *testing.T) {
	t.Run("stopped turn does not cancel in work and timer drops wait", func(t *testing.T) {
		g := ledgered(t, false)
		r := g.run(t)

		release := g.wire.hold()
		if err := g.a.Send(t.Context(), g.id, "stop this turn"); err != nil {
			t.Fatal(err)
		}
		g.wire.next(t)

		// Arm while the user message is already stored, matching the message UID of the stopped turn.
		uid := g.a.lastSent(r)
		if uid == "" {
			t.Fatal("expected stored user message UID")
		}
		w := armedWait{
			Session:  g.id,
			Profile:  "default",
			Provider: "acme",
			At:       time.Now().Add(time.Hour),
			Owner:    g.a.processKey(),
			Message:  uid,
		}
		persistWait(g.a, w)
		g.a.arm(w)

		if err := g.a.Stop(g.id); err != nil {
			t.Fatal(err)
		}
		release()
		waitIdle(t, r)

		// work leaves the wait armed on stopped turns, and the timer itself must drop it without retrying.
		if !g.a.waits.armed(g.id) {
			t.Fatal("stopped turn unexpectedly cancelled armed wait in work")
		}
		if got := g.a.lastSent(r); got != uid {
			t.Fatalf("lastSent = %q, want %q", got, uid)
		}

		w.At = time.Now().Add(-2 * time.Second)
		g.a.arm(w)
		waitNoWaits(t, g.a, "default", g.id)

		if g.wire.count() != 1 {
			t.Fatalf("provider calls = %d, want 1 (stopped turn must not be retried)", g.wire.count())
		}
	})

	t.Run("failure on another provider drops wait without retrying", func(t *testing.T) {
		g := ledgered(t, false)
		r := g.run(t)

		g.wire.answer("", errors.New("provider failure"), false)
		if err := g.a.Send(t.Context(), g.id, "failed elsewhere"); err != nil {
			t.Fatal(err)
		}
		g.wire.next(t)
		waitIdle(t, r)

		uid := g.a.lastSent(r)
		r.mu.Lock()
		r.failed = true
		r.heldOn = "other"
		r.limit = &agentv1.AccountExhausted{Provider: "other"}
		r.mu.Unlock()

		w := armedWait{
			Session:  g.id,
			Profile:  "default",
			Provider: "acme",
			At:       time.Now().Add(-2 * time.Second),
			Owner:    g.a.processKey(),
			Message:  uid,
		}
		persistWait(g.a, w)
		g.a.arm(w)
		waitNoWaits(t, g.a, "default", g.id)

		if g.wire.count() != 1 {
			t.Fatalf("provider calls = %d, want 1 (other-provider failure must not trigger retry)", g.wire.count())
		}
	})

	t.Run("non-limit failure on another provider with stale limit drops wait", func(t *testing.T) {
		g := ledgered(t, false)
		r := g.run(t)

		g.wire.answer("", errors.New("provider failure"), false)
		if err := g.a.Send(t.Context(), g.id, "stale limit"); err != nil {
			t.Fatal(err)
		}
		g.wire.next(t)
		waitIdle(t, r)

		uid := g.a.lastSent(r)
		r.mu.Lock()
		r.failed = true
		r.heldOn = ""
		r.limit = &agentv1.AccountExhausted{Provider: "acme"}
		r.sent = &sentRequest{route: provider.Route{Provider: "other"}}
		r.mu.Unlock()

		w := armedWait{
			Session:  g.id,
			Profile:  "default",
			Provider: "acme",
			At:       time.Now().Add(-2 * time.Second),
			Owner:    g.a.processKey(),
			Message:  uid,
		}
		persistWait(g.a, w)
		g.a.arm(w)
		waitNoWaits(t, g.a, "default", g.id)

		if g.wire.count() != 1 {
			t.Fatalf("provider calls = %d, want 1", g.wire.count())
		}
	})

	t.Run("adopted wait dropped after stopped turn in new process", func(t *testing.T) {
		dir := t.TempDir()
		g1 := newWaitRig(t, dir, "")
		r1 := g1.run(t)

		g1.wire.answer("", errors.New("account exhausted"), false)
		if err := g1.a.Send(t.Context(), g1.id, "adopted then stopped"); err != nil {
			t.Fatal(err)
		}
		g1.wire.next(t)
		waitIdle(t, r1)

		uid := g1.a.lastSent(r1)
		persistWait(g1.a, armedWait{
			Session:  g1.id,
			Profile:  "default",
			Provider: "acme",
			At:       time.Now().Add(time.Hour),
			Owner:    g1.a.processKey(),
			Message:  uid,
		})
		sessionID := g1.id
		g1.shut()

		g2 := newWaitRig(t, dir, sessionID)
		r2 := g2.run(t)
		if !g2.a.waits.armed(sessionID) {
			t.Fatal("expected adopted wait to be armed")
		}

		// Run a turn in the new process and stop it before the adopted timer fires.
		release := g2.wire.hold()
		if err := g2.a.Send(t.Context(), sessionID, "stopped after adopt"); err != nil {
			t.Fatal(err)
		}
		g2.wire.next(t)
		if err := g2.a.Stop(sessionID); err != nil {
			t.Fatal(err)
		}
		release()
		waitIdle(t, r2)

		// Fire an adopted wait directly with the current lastSent UID to verify ranHere blocks transcript fallback.
		w := armedWait{
			Session:  sessionID,
			Profile:  "default",
			Provider: "acme",
			At:       time.Now().Add(-2 * time.Second),
			Owner:    g2.a.processKey(),
			Message:  g2.a.lastSent(r2),
			adopted:  true,
		}
		persistWait(g2.a, w)
		g2.a.arm(w)
		waitNoWaits(t, g2.a, "default", sessionID)

		if g2.wire.count() != 1 {
			t.Fatalf("provider calls = %d, want 1", g2.wire.count())
		}
	})
}

// TestAccountWaitsArmedLifecycle verifies accountWaits.armed transitions across arm, cancelWait, and fire.
func TestAccountWaitsArmedLifecycle(t *testing.T) {
	g := ledgered(t, false)
	_ = g.run(t)

	if g.a.waits.armed(g.id) {
		t.Fatal("armed = true before arming")
	}

	w := armedWait{Session: g.id, Profile: "default", Provider: "acme", At: time.Now().Add(time.Hour), Owner: g.a.processKey()}
	persistWait(g.a, w)
	g.a.arm(w)
	if !g.a.waits.armed(g.id) {
		t.Fatal("armed = false after arming")
	}

	if !g.a.cancelWait("default", g.id) {
		t.Fatal("cancelWait = false, want true")
	}
	if g.a.waits.armed(g.id) {
		t.Fatal("armed = true after cancelWait")
	}

	w.At = time.Now().Add(-2 * time.Second)
	persistWait(g.a, w)
	g.a.arm(w)
	waitNoWaits(t, g.a, "default", g.id)
	if g.a.waits.armed(g.id) {
		t.Fatal("armed = true after fire")
	}
}

// TestCarryWaitsSurvivesUnwritableFileAndProfileMove verifies that carryWaits re-arms the timer when saving the waits file fails,
// and that Agent.Profile moves an armed wait to the target profile so later compaction preserves it.
func TestCarryWaitsSurvivesUnwritableFileAndProfileMove(t *testing.T) {
	t.Run("unwritable waits file still re-arms under next", func(t *testing.T) {
		g := ledgered(t, false)
		_ = g.run(t)
		w := armedWait{Session: g.id, Profile: "default", Provider: "acme", At: time.Now().Add(time.Hour), Owner: g.a.processKey()}
		g.a.arm(w)

		// A directory at the waits path forces fsx.UpdateJSON to fail on every platform.
		_ = os.Remove(g.a.waitsPath("default"))
		if err := os.MkdirAll(g.a.waitsPath("default"), 0o700); err != nil {
			t.Fatal(err)
		}
		next := g.id + "-next"
		g.a.carryWaits("default", g.id, next)
		if g.a.waits.armed(g.id) {
			t.Fatal("previous session wait is still armed after carryWaits")
		}
		if !g.a.waits.armed(next) {
			t.Fatal("next session wait was dropped when waits file update failed")
		}
	})

	t.Run("profile switch moves wait file and carryWaits preserves it", func(t *testing.T) {
		g := ledgered(t, false)
		_ = g.run(t)
		if err := os.MkdirAll(g.cfg.ProfileDir("work"), 0o700); err != nil {
			t.Fatal(err)
		}
		w := armedWait{Session: g.id, Profile: "default", Provider: "acme", At: time.Now().Add(time.Hour), Owner: g.a.processKey()}
		persistWait(g.a, w)
		g.a.arm(w)

		if _, err := g.a.Profile(t.Context(), g.id, "work"); err != nil {
			t.Fatalf("Profile switch to work failed: %v", err)
		}
		if len(readWaits(t, g.a, "default")) != 0 {
			t.Fatalf("default profile still has wait after move: %v", readWaits(t, g.a, "default"))
		}
		workWaits := readWaits(t, g.a, "work")
		if len(workWaits) != 1 || workWaits[0].Session != g.id || workWaits[0].Profile != "work" {
			t.Fatalf("work profile waits after move = %+v, want session %q in profile work", workWaits, g.id)
		}

		next := g.id + "-next"
		g.a.carryWaits("work", g.id, next)
		if !g.a.waits.armed(next) {
			t.Fatal("next session wait is not armed after carryWaits following profile switch")
		}
		workWaits = readWaits(t, g.a, "work")
		if len(workWaits) != 1 || workWaits[0].Session != next {
			t.Fatalf("work profile waits after carryWaits = %+v, want session %q", workWaits, next)
		}
	})
}
