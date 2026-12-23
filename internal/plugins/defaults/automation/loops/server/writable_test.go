package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	loopsconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/loops/config"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	loopsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/loops/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// loopsAt returns a Loops manager over a fresh default profile holding one session, with the profile's settings and the session ID.
func loopsAt(t *testing.T) (*Loops, *config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	stores := sessions.New(cfg, nil)
	// The process joins the settings folder's process list, as every icebath process does, so it can own the sessions it writes to.
	self, err := running.Join(dir, running.Process{Purpose: running.AsEmbedded})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { self.Close() })
	stores.Running(self)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&stores.Registry, cfg)
	loopsconfig.Register(cfg)
	host := runner.New(cfg, nil, &stores.Registry, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	store, err := stores.Of(cfg)
	if err != nil {
		t.Fatal(err)
	}
	session, err := store.Create(t.Context(), &sessionsv1.Session{Profile: cfg.Profile(), Title: "Chat"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		host.Close()
		stores.Close()
		cfg.Close()
	})
	return New(cfg, host, &stores.Registry), cfg, session.GetId()
}

// stored returns the loop and heartbeat set kept for session.
func stored(t *testing.T, loops *Loops, cfg *config.Config, session string) *Set {
	t.Helper()
	sets, err := loops.storeOf(cfg).Load()
	if err != nil {
		t.Fatal(err)
	}
	if sets[session] == nil {
		return &Set{}
	}
	return sets[session]
}

// Verify that changing the writable folders of a loop replaces them and keeps its run count, creation time and next wakeup.
func TestWritableReplacesFoldersAndKeepsTheSchedule(t *testing.T) {
	loops, cfg, session := loopsAt(t)
	ctx := t.Context()
	first, second := filepath.Join(t.TempDir(), "first"), filepath.Join(t.TempDir(), "second")
	if _, err := loops.SetLoop(ctx, cfg, session, LoopSpec{Interval: time.Hour, Prompt: "check the queue", Writable: []string{first}}); err != nil {
		t.Fatal(err)
	}
	if err := loops.storeOf(cfg).Change(ctx, func(sets map[string]*Set) error {
		sets[session].Loop.Fired = 3
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	was := *stored(t, loops, cfg, session).Loop
	said, err := loops.Writable(ctx, cfg, session, KindLoop, []string{second})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(said, second) {
		t.Fatalf("confirmation %q does not name %s", said, second)
	}
	loop := stored(t, loops, cfg, session).Loop
	if !slices.Equal(loop.Writable, []string{second}) {
		t.Fatalf("writable folders = %v, want [%s]", loop.Writable, second)
	}
	if loop.Fired != 3 || !loop.Created.Equal(was.Created) || !loop.Next.Equal(was.Next) || loop.Interval != time.Hour ||
		loop.Status != active {
		t.Fatalf("loop after the change = %+v, want the schedule of %+v", loop, was)
	}
	if _, err := loops.Writable(ctx, cfg, session, KindLoop, nil); err != nil {
		t.Fatal(err)
	}
	if left := stored(t, loops, cfg, session).Loop.Writable; len(left) != 0 {
		t.Fatalf("writable folders after clearing = %v, want none", left)
	}
}

// Verify that the SetWritable RPC reports a session without the kind asked for as NotFound and changes the kind that is set.
func TestSetWritableReportsAMissingHeartbeatAsNotFound(t *testing.T) {
	loops, cfg, session := loopsAt(t)
	ctx := t.Context()
	folder := filepath.Join(t.TempDir(), "work")
	if _, err := loops.SetLoop(ctx, cfg, session, LoopSpec{Prompt: "keep fixing the tests"}); err != nil {
		t.Fatal(err)
	}
	var missing unset
	if _, err := loops.Writable(ctx, cfg, session, KindHeartbeat, []string{folder}); !errors.As(err, &missing) {
		t.Fatalf("Writable on a session without a heartbeat returned %v, want an unset error", err)
	}
	s := &service{config: cfg, loops: loops}
	_, err := s.SetWritable(ctx, &loopsv1.SetWritableRequest{Session: session, Kind: KindHeartbeat, Writable: []string{folder}})
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("SetWritable for a missing heartbeat returned %v, want NotFound", err)
	}
	_, err = s.SetWritable(ctx, &loopsv1.SetWritableRequest{Session: session, Kind: "cron", Writable: []string{folder}})
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("SetWritable for an unknown kind returned %v, want InvalidArgument", err)
	}
	changed, err := s.SetWritable(ctx, &loopsv1.SetWritableRequest{Session: session, Kind: KindLoop, Writable: []string{folder}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(changed.GetMessage(), folder) {
		t.Fatalf("SetWritable message %q does not name %s", changed.GetMessage(), folder)
	}
	if got := stored(t, loops, cfg, session); got.Heartbeat != nil || !slices.Equal(got.Loop.Writable, []string{folder}) {
		t.Fatalf("stored set = loop %+v heartbeat %+v, want the loop writable to %s", got.Loop, got.Heartbeat, folder)
	}
}

// Verify that a sender who may not lower a protection of the whole session may remove writable folders of a heartbeat but never add
// one, while a chat sender who may lower one, and the local user, may add one.
func TestWritableKeepsGuardedSendersFromAddingFolders(t *testing.T) {
	loops, cfg, session := loopsAt(t)
	ctx := t.Context()
	kept, extra, more := filepath.Join(t.TempDir(), "kept"), filepath.Join(t.TempDir(), "extra"), filepath.Join(t.TempDir(), "more")
	if _, err := loops.SetHeartbeat(ctx, cfg, session, time.Hour, "read the inbox", []string{kept}); err != nil {
		t.Fatal(err)
	}
	why := "This session answers everyone in this chat, so a protection cannot be turned off for all of them from here."
	guarded := tools.WithGuard(tools.WithAuthor(ctx, tools.Author{ID: "user-a", Name: "User A"}), why)
	_, err := loops.Writable(guarded, cfg, session, KindHeartbeat, []string{kept, extra})
	if err == nil || !strings.Contains(err.Error(), why) || !strings.Contains(err.Error(), extra) {
		t.Fatalf("a guarded sender adding a writable folder got %v, want a refusal naming %s with the guard", err, extra)
	}
	if got := stored(t, loops, cfg, session).Heartbeat.Writable; !slices.Equal(got, []string{kept}) {
		t.Fatalf("writable folders after a refused change = %v, want [%s]", got, kept)
	}
	if _, err := loops.Writable(guarded, cfg, session, KindHeartbeat, nil); err != nil {
		t.Fatalf("a guarded sender could not remove writable folders: %v", err)
	}
	if got := stored(t, loops, cfg, session).Heartbeat.Writable; len(got) != 0 {
		t.Fatalf("writable folders after a guarded sender removed them = %v, want none", got)
	}
	// The admin of a direct chat of their own carries no guard, and may add a folder as they may turn approvals off.
	owner := tools.WithAuthor(ctx, tools.Author{ID: "user-b", Name: "User B"})
	if _, err := loops.Writable(owner, cfg, session, KindHeartbeat, []string{extra}); err != nil {
		t.Fatalf("a chat sender without a guard could not add a writable folder: %v", err)
	}
	if _, err := loops.Writable(ctx, cfg, session, KindHeartbeat, []string{extra, more}); err != nil {
		t.Fatalf("the local user could not add a writable folder: %v", err)
	}
	if got := stored(t, loops, cfg, session).Heartbeat.Writable; !slices.Equal(got, []string{extra, more}) {
		t.Fatalf("writable folders after the local user added one = %v, want [%s %s]", got, extra, more)
	}
}

// Verify that a folder change reaches the loop an earlier session in the compression lineage still holds while its wakeup runs, and
// leaves the continuation without a loop of its own.
func TestWritableReachesTheLoopAnEarlierSessionStillHolds(t *testing.T) {
	loops, cfg, session := loopsAt(t)
	ctx := t.Context()
	folder := filepath.Join(t.TempDir(), "work")
	if _, err := loops.SetLoop(ctx, cfg, session, LoopSpec{Interval: time.Hour, Prompt: "check the queue"}); err != nil {
		t.Fatal(err)
	}
	if err := loops.storeOf(cfg).Change(ctx, func(sets map[string]*Set) error {
		sets[session].Loop.Awaiting, sets[session].Loop.Claim = true, "claim-a"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	store, err := loops.host.Store(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// A transcript is continued by the process that runs its session.
	if err := store.Own(ctx, session); err != nil {
		t.Fatal(err)
	}
	_, _, revision, err := store.TranscriptMark(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	next, err := store.Continue(ctx, session, revision, &sessionsv1.Session{},
		[]*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "so far", Summary: true}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := loops.Writable(ctx, cfg, next.GetId(), KindLoop, []string{folder}); err != nil {
		t.Fatalf("Writable on the continuation returned %v, want the earlier session's loop changed", err)
	}
	if got := stored(t, loops, cfg, session).Loop; got == nil || !slices.Equal(got.Writable, []string{folder}) || !got.Awaiting {
		t.Fatalf("loop held by the earlier session = %+v, want it still running with writable [%s]", got, folder)
	}
	if got := stored(t, loops, cfg, next.GetId()); got.Loop != nil {
		t.Fatalf("continuation holds loop %+v, want none until the wakeup ends", got.Loop)
	}
}

// driving is a runner driver that reports every session idle and hands each run it drives to the test.
type driving struct {
	runs chan *runner.Run
}

func (driving) Sources() []runner.Source { return nil }

func (d driving) Drive(_ context.Context, run *runner.Run) (runner.Reply, error) {
	d.runs <- run
	return runner.Reply{Session: run.Session, Text: "Checked."}, nil
}

func (driving) Note(context.Context, string, string) error { return nil }

func (driving) Idle(string) bool { return true }

// Verify that a loop wakeup runs as the chat sender who set the loop, so the agent holds a command in it to that sender's standing.
func TestWakeupsRunAsThePersonWhoSetThem(t *testing.T) {
	loops, cfg, session := loopsAt(t)
	drove := driving{runs: make(chan *runner.Run, 1)}
	loops.host.Register(drove)
	sender := tools.Author{ID: "user-a", Name: "User A"}
	if _, err := loops.SetLoop(tools.WithAuthor(t.Context(), sender), cfg, session, LoopSpec{Interval: time.Hour,
		Prompt: "/heartbeat writable /"}); err != nil {
		t.Fatal(err)
	}
	if !loops.due(t.Context(), cfg) {
		t.Fatal("due reported no loops on a profile with one")
	}
	run := <-drove.runs
	if run.Author != sender || run.Session != session || run.Text != "/heartbeat writable /" {
		t.Fatalf("wakeup ran as %+v in %s with %q, want %+v in %s", run.Author, run.Session, run.Text, sender, session)
	}
}

// Verify that /loop writable replaces the folders, quoted names included, shows them when bare, and removes them with clear, and that
// /heartbeat writable refuses a session without a heartbeat.
func TestSlashWritableShowsReplacesAndClearsFolders(t *testing.T) {
	loops, cfg, session := loopsAt(t)
	ctx := t.Context()
	plain, spaced := filepath.Join(t.TempDir(), "plain"), filepath.Join(t.TempDir(), "with space")
	if _, err := loops.Loop(ctx, cfg, session, "5m check the deploy"); err != nil {
		t.Fatal(err)
	}
	if _, err := loops.Loop(ctx, cfg, session, "writable "+plain+` "`+spaced+`"`); err != nil {
		t.Fatal(err)
	}
	loop := stored(t, loops, cfg, session).Loop
	if !slices.Equal(loop.Writable, []string{plain, spaced}) {
		t.Fatalf("writable folders = %v, want [%s %s]", loop.Writable, plain, spaced)
	}
	if loop.Prompt != "check the deploy" || loop.Interval != 5*time.Minute {
		t.Fatalf("loop after /loop writable = %+v, want the loop set before", loop)
	}
	said, err := loops.Loop(ctx, cfg, session, "writable")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(said, plain) || !strings.Contains(said, spaced) {
		t.Fatalf("/loop writable said %q, want both folders", said)
	}
	if _, err := loops.Loop(ctx, cfg, session, "WRITABLE clear"); err != nil {
		t.Fatal(err)
	}
	if got := stored(t, loops, cfg, session).Loop.Writable; len(got) != 0 {
		t.Fatalf("writable folders after /loop writable clear = %v, want none", got)
	}
	var missing unset
	if _, err := loops.Heartbeat(ctx, cfg, session, "writable "+plain); !errors.As(err, &missing) {
		t.Fatalf("/heartbeat writable without a heartbeat returned %v, want an unset error", err)
	}
}
