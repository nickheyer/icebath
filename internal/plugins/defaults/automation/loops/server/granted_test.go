package server

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

// chats is a runner registrant that answers for chat senders in the sessions it names, as the chat app fronting each does.
type chats map[string]runner.Allowance

func (chats) Sources() []runner.Source { return nil }

func (c chats) Allows(_ context.Context, _ *config.Config, session string, _ tools.Author) (runner.Allowance, bool) {
	allowed, fronts := c[session]
	return allowed, fronts
}

// Verify that a wakeup a chat sender set changes files in its writable folders without asking only while that sender may still lower a
// protection in the session's chat: a sender restricted since, and one nobody answers for, get no folders, a sender who still may
// keeps them, and a loop the local user set keeps them whatever the chat says.
func TestWakeupsLoseTheirFoldersWhenTheirSetterLosesStanding(t *testing.T) {
	sender := tools.Author{ID: "user-a", Name: "User A"}
	for _, c := range []struct {
		name  string
		by    tools.Author
		front *runner.Allowance
		gets  bool
	}{
		{"a sender who may still lower a protection", sender, &runner.Allowance{Platform: "chatapp-a"}, true},
		{"a sender restricted since", sender, &runner.Allowance{Platform: "chatapp-a", Guarded: "Only an admin of this chat can."}, false},
		{"a sender nobody answers for", sender, nil, false},
		{"the local user", tools.Author{}, &runner.Allowance{Platform: "chatapp-a", Guarded: "Only an admin of this chat can."}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			loops, cfg, session := loopsAt(t)
			ctx := t.Context()
			drove := driving{runs: make(chan *runner.Run, 1)}
			loops.host.Register(drove)
			fronted := chats{}
			if c.front != nil {
				fronted[session] = *c.front
			}
			loops.host.Register(fronted)
			folder := filepath.Join(t.TempDir(), "site")
			if _, err := loops.SetLoop(tools.WithAuthor(ctx, c.by), cfg, session, LoopSpec{Interval: time.Hour, Prompt: "Publish the site.",
				Writable: []string{folder}}); err != nil {
				t.Fatal(err)
			}
			if !loops.due(ctx, cfg) {
				t.Fatal("due reported no loops on a profile with one")
			}
			run := <-drove.runs
			if run.Session != session || run.Author != c.by {
				t.Fatalf("wakeup ran as %+v in %s, want %+v in %s", run.Author, run.Session, c.by, session)
			}
			if got := run.Settings[toolsconfig.WriteSafeRoot]; (got == folder) != c.gets {
				t.Errorf("wakeup changes files without asking in %v, want the folder given %v", got, c.gets)
			}
		})
	}
}

// Verify that a sender who may not lower a protection cannot set a loop or a heartbeat that names writable folders, and that the same
// loop without folders is set.
func TestGuardedSendersSetNoScheduleWithFolders(t *testing.T) {
	loops, cfg, session := loopsAt(t)
	guarded := tools.WithGuard(tools.WithAuthor(t.Context(), tools.Author{ID: "user-a", Name: "User A"}), "Several people share this chat.")
	folder := filepath.Join(t.TempDir(), "site")
	if _, err := loops.SetLoop(guarded, cfg, session, LoopSpec{Interval: time.Hour, Prompt: "Publish the site.",
		Writable: []string{folder}}); err == nil {
		t.Fatal("a guarded sender set a loop that changes files without asking")
	}
	if got := stored(t, loops, cfg, session); got != nil && got.Loop != nil {
		t.Fatalf("a refused loop was stored: %+v", got.Loop)
	}
	if _, err := loops.SetLoop(guarded, cfg, session, LoopSpec{Interval: time.Hour, Prompt: "Publish the site."}); err != nil {
		t.Fatalf("a guarded sender's loop without folders was refused: %v", err)
	}
}
