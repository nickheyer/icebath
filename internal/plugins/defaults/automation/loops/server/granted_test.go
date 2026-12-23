package server

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	loopsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/loops/v1"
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
	if _, err := loops.SetHeartbeat(guarded, cfg, session, time.Hour, "Publish the site.", []string{folder}); err == nil {
		t.Fatal("a guarded sender set a heartbeat that changes files without asking")
	}
	if got := stored(t, loops, cfg, session); got.Heartbeat != nil {
		t.Fatalf("a refused heartbeat was stored: %+v", got.Heartbeat)
	}
	if _, err := loops.SetHeartbeat(guarded, cfg, session, time.Hour, "Publish the site.", nil); err != nil {
		t.Fatalf("a guarded sender's heartbeat without folders was refused: %v", err)
	}
	if _, err := loops.SetHeartbeat(t.Context(), cfg, session, time.Hour, "Publish the site.", []string{folder}); err != nil {
		t.Fatalf("the local user's heartbeat with folders was refused: %v", err)
	}
	if got := stored(t, loops, cfg, session); got.Heartbeat == nil || len(got.Heartbeat.Writable) != 1 || got.Heartbeat.Writable[0] != folder {
		t.Fatalf("the local user's heartbeat = %+v, want it to change files in %s without asking", got.Heartbeat, folder)
	}
}

// Verify that LoopsService.SetLoop and SetHeartbeat hold a client that names writable folders to CanLower (server.Demand), as
// LoopsService.SetWritable is held, so a client that may not lower a protection sets no folders a wakeup changes without asking through
// them, while the same client sets a loop and a heartbeat without folders.
func TestClientsSetNoScheduleWithFoldersWithoutCanLower(t *testing.T) {
	loops, cfg, session := loopsAt(t)
	svc := &service{config: cfg, loops: loops}
	folder := filepath.Join(t.TempDir(), "site")
	held := func(err error) bool {
		return connect.CodeOf(err) == connect.CodePermissionDenied && strings.Contains(err.Error(), "does not allow")
	}
	servertest.Ticketed(t, cfg)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		if _, err := svc.SetLoop(ctx, &loopsv1.SetLoopRequest{Profile: "default", Session: session, Every: "1h", Prompt: "Publish the site.",
			Writable: []string{folder}}); !held(err) {
			t.Errorf("LoopsService.SetLoop with a writable folder through a ticket without CanLower = %v, want PermissionDenied", err)
		}
		if _, err := svc.SetHeartbeat(ctx, &loopsv1.SetHeartbeatRequest{Profile: "default", Session: session, Every: "1h",
			Prompt: "Publish the site.", Writable: []string{folder}}); !held(err) {
			t.Errorf("LoopsService.SetHeartbeat with a writable folder through a ticket without CanLower = %v, want PermissionDenied", err)
		}
		if got := stored(t, loops, cfg, session); got.Loop != nil || got.Heartbeat != nil {
			t.Errorf("a refused schedule was stored: loop %+v, heartbeat %+v", got.Loop, got.Heartbeat)
		}
		if _, err := svc.SetLoop(ctx, &loopsv1.SetLoopRequest{Profile: "default", Session: session, Every: "1h",
			Prompt: "Publish the site."}); err != nil {
			t.Errorf("LoopsService.SetLoop without folders through a ticket without CanLower = %v, want it set", err)
		}
		if _, err := svc.SetHeartbeat(ctx, &loopsv1.SetHeartbeatRequest{Profile: "default", Session: session, Every: "1h",
			Prompt: "Publish the site."}); err != nil {
			t.Errorf("LoopsService.SetHeartbeat without folders through a ticket without CanLower = %v, want it set", err)
		}
	})
	if _, err := svc.SetLoop(t.Context(), &loopsv1.SetLoopRequest{Profile: "default", Session: session, Every: "1h",
		Prompt: "Publish the site.", Writable: []string{folder}}); err != nil {
		t.Fatalf("LoopsService.SetLoop with a writable folder from a caller no guard holds = %v, want it set", err)
	}
	if got := stored(t, loops, cfg, session); got.Loop == nil || len(got.Loop.Writable) != 1 || got.Loop.Writable[0] != folder {
		t.Fatalf("the loop set by a caller no guard holds = %+v, want it to change files in %s without asking", got.Loop, folder)
	}
}
