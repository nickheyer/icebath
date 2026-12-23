package notify

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// waking is a runner driver that reports every session idle and hands each run it drives to the test.
type waking struct {
	runs chan *runner.Run
}

func (waking) Sources() []runner.Source { return nil }

func (d waking) Drive(_ context.Context, run *runner.Run) (runner.Reply, error) {
	d.runs <- run
	return runner.Reply{Session: run.Session, Text: "Noted."}, nil
}

func (waking) Note(context.Context, string, string) error { return nil }

func (waking) Idle(string) bool { return true }

// Verify that a wake runs as the chat sender who asked for it, else as the chat sender whose task it reports on, and as the local user
// only when nobody in a chat had a hand in either.
func TestWakesRunAsTheChatSenderBehindThem(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	stores := sessions.New(cfg, nil)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&stores.Registry, cfg)
	kanbanconfig.Register(cfg)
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
	runs := make(chan *runner.Run, 1)
	host.Register(waking{runs: runs})
	boards := board.New(cfg, nil, host, nil, nil)
	t.Cleanup(func() {
		boards.Close()
		host.Close()
		stores.Close()
		cfg.Close()
	})
	ctx := t.Context()
	kept, err := stores.Of(cfg)
	if err != nil {
		t.Fatal(err)
	}
	session, err := kept.Create(ctx, &sessionsv1.Session{Profile: cfg.Profile(), Title: "Chat"})
	if err != nil {
		t.Fatal(err)
	}
	store, err := boards.Open(board.Default)
	if err != nil {
		t.Fatal(err)
	}
	n := New(cfg, boards, host, nil)
	creator, subscriber := tools.Author{ID: "user-a", Name: "User A"}, tools.Author{ID: "user-b", Name: "User B"}
	for _, c := range []struct {
		name        string
		task, asked tools.Author
		want        tools.Author
	}{
		{"subscriber", creator, subscriber, subscriber},
		{"creator", creator, tools.Author{}, creator},
		{"local", tools.Author{}, tools.Author{}, tools.Author{}},
	} {
		made, err := store.Create(ctx, board.Spec{Title: "Task for " + c.name, Assignee: "default", By: c.task})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Subscribe(ctx, board.Subscription{Task: made.Task.ID, Place: board.PlaceSession, Chat: session.GetId(),
			Profile: cfg.Profile(), Mode: board.ModeWake, By: c.asked}); err != nil {
			t.Fatal(err)
		}
		subs, err := store.Subscriptions(ctx, made.Task.ID, nil)
		if err != nil || len(subs) != 1 {
			t.Fatalf("%s: subscriptions = %+v, %v; want one", c.name, subs, err)
		}
		woke, err := n.rouse(ctx, cfg, store, subs[0], made.Task, "[kanban] "+made.Task.ID+" finished.")
		if err != nil || woke != session.GetId() {
			t.Fatalf("%s: rouse = %q, %v; want %s", c.name, woke, err, session.GetId())
		}
		if run := <-runs; run.Author != c.want || run.Session != session.GetId() {
			t.Fatalf("%s: wake ran as %+v in %s, want %+v in %s", c.name, run.Author, run.Session, c.want, session.GetId())
		}
	}
}

// refusing is a runner registrant that refuses one sender for as long as why holds a sentence.
type refusing struct {
	sender string
	why    *string
}

func (refusing) Sources() []runner.Source { return nil }

func (r refusing) Refuses(_ context.Context, _ *config.Config, _ string, author tools.Author) string {
	if author.ID != r.sender {
		return ""
	}
	return *r.why
}

// Verify that a wake a chat sender asked for waits while that sender may not write in the session's chat and is sent once they may,
// and that a wake nobody in a chat asked for is sent whatever the chat says of anyone.
func TestWakesWaitWhileTheirSenderMayNotWrite(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	stores := sessions.New(cfg, nil)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&stores.Registry, cfg)
	kanbanconfig.Register(cfg)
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
	runs := make(chan *runner.Run, 1)
	host.Register(waking{runs: runs})
	why := "The person who set it is no longer allowed to use this chat."
	host.Register(refusing{sender: "user-a", why: &why})
	boards := board.New(cfg, nil, host, nil, nil)
	t.Cleanup(func() {
		boards.Close()
		host.Close()
		stores.Close()
		cfg.Close()
	})
	ctx := t.Context()
	kept, err := stores.Of(cfg)
	if err != nil {
		t.Fatal(err)
	}
	session, err := kept.Create(ctx, &sessionsv1.Session{Profile: cfg.Profile(), Title: "Chat"})
	if err != nil {
		t.Fatal(err)
	}
	store, err := boards.Open(board.Default)
	if err != nil {
		t.Fatal(err)
	}
	n := New(cfg, boards, host, nil)
	sender := tools.Author{ID: "user-a", Name: "User A"}
	woken := func(title string, by tools.Author) (string, error) {
		t.Helper()
		made, err := store.Create(ctx, board.Spec{Title: title, Assignee: "default"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Subscribe(ctx, board.Subscription{Task: made.Task.ID, Place: board.PlaceSession, Chat: session.GetId(),
			Profile: cfg.Profile(), Mode: board.ModeWake, By: by}); err != nil {
			t.Fatal(err)
		}
		subs, err := store.Subscriptions(ctx, made.Task.ID, nil)
		if err != nil || len(subs) != 1 {
			t.Fatalf("%s: subscriptions = %+v, %v; want one", title, subs, err)
		}
		return n.rouse(ctx, cfg, store, subs[0], made.Task, "[kanban] "+made.Task.ID+" finished.")
	}
	woke, err := woken("Task a refused sender follows", sender)
	if _, held := errors.AsType[*senderHeld](err); !held || woke != "" || len(runs) != 0 {
		t.Fatalf("wake for a sender who may not write = %q, %v with %d runs; want it held and nothing sent", woke, err, len(runs))
	}
	why = ""
	if woke, err := woken("Task an admitted sender follows", sender); err != nil || woke != session.GetId() {
		t.Fatalf("wake once the sender may write = %q, %v; want %s", woke, err, session.GetId())
	}
	if run := <-runs; run.Author != sender {
		t.Fatalf("wake once the sender may write ran as %+v, want %+v", run.Author, sender)
	}
	why = "The person who set it is no longer allowed to use this chat."
	if woke, err := woken("Task the local user follows", tools.Author{}); err != nil || woke != session.GetId() {
		t.Fatalf("the local user's wake = %q, %v; want %s", woke, err, session.GetId())
	}
	if run := <-runs; run.Author != (tools.Author{}) {
		t.Fatalf("the local user's wake ran as %+v, want nobody", run.Author)
	}
}

// Verify that handoffTool returns the tool for each handoff event kind, that unnumbered strips a stored-name suffix, and that reviewed
// hides local paths in reviewer feedback.
func TestHandoffNamesAndReviewedPaths(t *testing.T) {
	for kind, want := range map[string]string{board.EventCompleted: "kanban_complete", board.EventReview: "kanban_request_review"} {
		if got, ok := handoffTool(kind); !ok || got != want {
			t.Errorf("handoffTool(%q) = %q, %v, want %q", kind, got, ok, want)
		}
	}
	if got, ok := handoffTool(board.EventBlocked); ok || got != "" {
		t.Errorf("handoffTool(%q) = %q, %v, want a refusal", board.EventBlocked, got, ok)
	}
	for name, want := range map[string]string{"notes (2).tar.gz": "notes.tar.gz", "notes (12)": "notes", "notes.tar (2).gz": "notes.tar (2).gz",
		"notes (x).md": "notes (x).md", "plain.md": "plain.md"} {
		if got := unnumbered(name); got != want {
			t.Errorf("unnumbered(%q) = %q, want %q", name, got, want)
		}
	}
	for said, want := range map[string]string{"see /home/me/x.log, then retry": "see [local path], then retry",
		`fix C:\Users\me\a.txt now`: "fix [local path] now", "open https://host/home/x": "open https://host/home/x"} {
		if got := reviewed(said); got != want {
			t.Errorf("reviewed(%q) = %q, want %q", said, got, want)
		}
	}
}
