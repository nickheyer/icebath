package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// TestHeldOffSaysWhySummarizingWaits verifies heldOff formatting across cooldown, backoff, ineffective, exhausted, and fallback reasons.
func TestHeldOffSaysWhySummarizingWaits(t *testing.T) {
	for reason, want := range map[string]string{
		"cooldown:90":            "for " + strs.About(90*time.Second) + " after a failed attempt",
		"cooldown":               "after a failed attempt",
		"structural_backoff:600": "for " + strs.About(600*time.Second) + " because recent summaries freed little space",
		"ineffective":            "because recent summaries freed zero space",
		"attempts_exhausted:3":   "for the rest of this reply after 3 attempts",
		"attempts_exhausted:1":   "for the rest of this reply after 1 attempt",
		"attempts_exhausted":     "for the rest of this reply",
		"lock:another":           "by the summary engine",
		"":                       "by the summary engine",
	} {
		if got := heldOff(reason); got != want {
			t.Errorf("heldOff(%q) = %q, want %q", reason, got, want)
		}
	}
}

// TestSweepKeepsWhatAnyMessageNames verifies that sweep collects orphaned spill files, deletes expired unreferenced files
// on the profile, preserves files referenced by any message or profile, and runs only once per profile (defect 7.12).
func TestSweepKeepsWhatAnyMessageNames(t *testing.T) {
	dir := t.TempDir()
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	host := sessions.New(cfg, nil)
	self, err := running.Join(dir, running.Process{Purpose: running.AsEmbedded})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { self.Close() })
	host.Running(self)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&host.Registry, cfg)
	t.Cleanup(func() { host.Close() })
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	saved := func(profile, name string) string {
		return filepath.Join(cfg.ProfileDir(profile), filepath.FromSlash(tools.SpillDir), name)
	}
	write := func(profile, name string, at time.Time) {
		t.Helper()
		path := saved(profile, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	there := func(profile, name string) bool {
		_, err := os.Stat(saved(profile, name))
		return err == nil
	}
	store, err := host.Current()
	if err != nil {
		t.Fatal(err)
	}
	create := func(profile string, message *sessionsv1.Message) string {
		t.Helper()
		session, err := store.Create(ctx, &sessionsv1.Session{Directory: dir, Profile: profile, Source: "testapp"})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Own(ctx, session.GetId()); err != nil {
			t.Fatal(err)
		}
		defer store.Disown(context.Background(), session.GetId())
		if err := store.Append(ctx, session.GetId(), message); err != nil {
			t.Fatal(err)
		}
		return session.GetId()
	}
	old, young := time.Now().Add(-120*24*time.Hour), time.Now()
	for _, name := range []string{"model.txt", "elsewhere.txt", "stale.txt"} {
		write("default", name, old)
	}
	write("default", "fresh.txt", young)
	write("work", "retired.txt", young)
	create("default", &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "short", Sent: "full text in " + saved("default", "model.txt"),
		ModelOnly: true})
	create("work", &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "see " + saved("default", "elsewhere.txt")})
	gone := create("work", &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "see " + saved("work", "retired.txt")})
	if _, err := store.Delete(ctx, gone); err != nil {
		t.Fatal(err)
	}

	a := newTestAgent(t, cfg, &host.Registry)
	a.sweep(cfg.In("default"))
	a.working.Wait()
	for _, file := range []struct {
		profile, name string
		kept          bool
	}{
		{"default", "model.txt", true}, {"default", "elsewhere.txt", true}, {"default", "stale.txt", false}, {"default", "fresh.txt", true},
		{"work", "retired.txt", false},
	} {
		if there(file.profile, file.name) != file.kept {
			t.Fatalf("after first sweep, %s in %s exists=%v, want %v", file.name, file.profile, !file.kept, file.kept)
		}
	}
	if retired, err := store.RetiredSpill(ctx); err != nil || len(retired) != 0 {
		t.Fatalf("remaining retired spill candidates = %v, err = %v", retired, err)
	}

	write("default", "later.txt", old)
	a.sweep(cfg.In("default"))
	a.working.Wait()
	if !there("default", "later.txt") {
		t.Fatal("second sweep call on same profile should not run again")
	}
}

// waitForPendingPrompt polls until session has a pending approval prompt and returns its ID.
func waitForPendingPrompt(t *testing.T, a *Agent, session string) string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if pending := a.approvals.Pending(session); len(pending) > 0 {
			return pending[0].ID
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for pending approval prompt on %s", session)
	return ""
}

// TestHelloReplayFollowsCompaction verifies that Greet replays events and open requests across an in-profile compaction continuation.
func TestHelloReplayFollowsCompaction(t *testing.T) {
	t.Setenv("ICEBATH_NO_CONFIRM", "")
	t.Setenv("ICEBATH_YOLO_MODE", "")
	w := newWindowRig(t)
	ctx := t.Context()
	parentID := w.id
	r := w.run(t)

	r.mu.Lock()
	r.publish(noticeEvent("before compaction"))
	watermark, epoch := w.a.sequencer.position(r)
	r.mu.Unlock()

	_, _, revision, err := w.store.TranscriptMark(ctx, parentID)
	if err != nil {
		t.Fatal(err)
	}
	child, err := w.store.Continue(ctx, parentID, revision, &sessionsv1.Session{}, viewMessages("summary", 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	childID := child.GetId()
	if err := w.a.moveOnto(ctx, r, childID); err != nil {
		t.Fatal(err)
	}

	confirmCtx, cancelConfirm := context.WithCancel(ctx)
	confirmDone := make(chan struct{})
	go func() {
		defer close(confirmDone)
		w.a.approvals.Confirm(confirmCtx, approvals.Context{Session: childID, Config: w.cfg.In("default"), Source: "tui", Viewer: true},
			"clear", "confirm clear")
	}()
	defer func() {
		cancelConfirm()
		<-confirmDone
	}()
	promptID := waitForPendingPrompt(t, w.a, childID)

	partMsg, err := (&service{agent: w.a}).Greet(ctx, server.Hello{
		Profile:    "default",
		Watermarks: map[string]int64{parentID: int64(watermark)},
		Epochs:     map[string]string{parentID: epoch},
	})
	if err != nil {
		t.Fatalf("Greet failed: %v", err)
	}
	part, ok := partMsg.(*agentv1.HelloPart)
	if !ok {
		t.Fatalf("Greet returned %T, want *agentv1.HelloPart", partMsg)
	}
	if len(part.GetSessions()) != 1 {
		t.Fatalf("replayed sessions = %d, want 1", len(part.GetSessions()))
	}
	rep := part.GetSessions()[0]
	if rep.GetSessionId() != parentID {
		t.Errorf("SessionReplay.SessionId = %q, want parent %q", rep.GetSessionId(), parentID)
	}
	if rep.GetError() != "" || rep.GetTruncated() {
		t.Fatalf("SessionReplay error=%q truncated=%v, want neither", rep.GetError(), rep.GetTruncated())
	}
	if !slices.ContainsFunc(rep.GetEvents(), func(ev *agentv1.WatchResponse) bool { return ev.GetContinued() == childID }) {
		t.Fatalf("replayed events did not include Continued(%q): %v", childID, rep.GetEvents())
	}
	if !slices.ContainsFunc(part.GetOpenRequests(), func(open *agentv1.OpenRequest) bool {
		return open.GetKind() == "approval" && open.GetSessionId() == childID && open.GetApproval().GetId() == promptID
	}) {
		t.Fatalf("OpenRequests = %v, want approval %q on child %q", part.GetOpenRequests(), promptID, childID)
	}
}

// TestApproveFollowsCompactedLeasePrompt verifies that Agent.Approve and Chats.ObserveCard resolve against the run's compacted session.
func TestApproveFollowsCompactedLeasePrompt(t *testing.T) {
	t.Setenv("ICEBATH_NO_CONFIRM", "")
	t.Setenv("ICEBATH_YOLO_MODE", "")
	w := newWindowRig(t)
	ctx := t.Context()
	parentID := w.id
	r := w.run(t)

	lease := w.a.approvals.Acquire(parentID)
	defer lease.Release()
	confirmCtx, cancelConfirm := context.WithCancel(ctx)
	approved := make(chan bool, 1)
	go func() {
		ok, _ := w.a.approvals.Confirm(confirmCtx, approvals.Context{Session: parentID, Config: w.cfg.In("default"), Source: "tui", Viewer: true,
			Lease: lease}, "clear", "confirm clear")
		approved <- ok
	}()
	defer cancelConfirm()
	promptID := waitForPendingPrompt(t, w.a, parentID)

	_, _, revision, err := w.store.TranscriptMark(ctx, parentID)
	if err != nil {
		t.Fatal(err)
	}
	child, err := w.store.Continue(ctx, parentID, revision, &sessionsv1.Session{}, viewMessages("summary", 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	childID := child.GetId()
	if err := w.a.moveOnto(ctx, r, childID); err != nil {
		t.Fatal(err)
	}

	settled := make(chan string, 1)
	if !(Chats{Agent: w.a}).ObserveCard(parentID, promptID, func(reason string) { settled <- reason }) {
		t.Fatal("Chats.ObserveCard on parent ID returned false after compaction")
	}
	count, err := w.a.Approve(ctx, parentID, approvals.Answer{ID: promptID, Choice: approvals.Once})
	if err != nil || count != 1 {
		t.Fatalf("Agent.Approve(parent) = (%d, %v), want (1, nil)", count, err)
	}
	if !<-approved {
		t.Fatal("Confirm returned false after approval")
	}
	if reason := <-settled; reason != approvals.SettledResolved {
		t.Fatalf("ObserveCard settlement reason = %q, want %q", reason, approvals.SettledResolved)
	}
}

// TestStopRunHaltsAfterCompaction verifies that stopRun halts a run even after moveOnto changes its session ID.
func TestStopRunHaltsAfterCompaction(t *testing.T) {
	w := newWindowRig(t)
	ctx := t.Context()
	parentID := w.id
	r := w.run(t)

	stopped := false
	r.mu.Lock()
	r.busy = true
	r.turnID = "turn-compacted"
	r.stop = func() { stopped = true }
	r.mu.Unlock()

	_, _, revision, err := w.store.TranscriptMark(ctx, parentID)
	if err != nil {
		t.Fatal(err)
	}
	child, err := w.store.Continue(ctx, parentID, revision, &sessionsv1.Session{}, viewMessages("summary", 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.a.moveOnto(ctx, r, child.GetId()); err != nil {
		t.Fatal(err)
	}
	if r.sessionID() != child.GetId() {
		t.Fatalf("run session ID = %q, want %q", r.sessionID(), child.GetId())
	}

	got, err := w.a.stopRun(r, "turn-compacted")
	if err != nil || got != "turn-compacted" {
		t.Fatalf("stopRun = (%q, %v), want (%q, nil)", got, err, "turn-compacted")
	}
	r.mu.Lock()
	halt := r.halt
	r.busy = false
	r.mu.Unlock()
	if !stopped || halt != hooks.StopAsked {
		t.Fatalf("after stopRun: stopped=%v halt=%q, want (true, %q)", stopped, halt, hooks.StopAsked)
	}
}
