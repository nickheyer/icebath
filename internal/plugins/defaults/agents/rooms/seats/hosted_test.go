package seats

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/link"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// guestDriver is a runner driver that hands each run it drives to the test and answers at once.
type guestDriver struct {
	runs chan *runner.Run
}

func (guestDriver) Sources() []runner.Source { return nil }

func (d guestDriver) Drive(_ context.Context, run *runner.Run) (runner.Reply, error) {
	d.runs <- run
	return runner.Reply{Session: run.Session, Text: "Done."}, nil
}

func (guestDriver) Note(context.Context, string, string) error { return nil }

func (guestDriver) Idle(string) bool { return true }

// Verify that a run another icebath's room dispatches to a seat here runs as a bot naming that room host, never as the local user, so a
// prompt such as /yolo is held to what a bot may do.
func TestGuestRunsRunAsTheRoomHost(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	stores := sessions.New(cfg, nil)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&stores.Registry, cfg)
	host := runner.New(cfg, &tools.Registry{}, &stores.Registry, nil)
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
	host.Register(guestDriver{runs: runs})
	store := room.New(cfg, host)
	s := New(cfg, store, host, nil, approvals.New(cfg, &auxiliary.Auxiliary{}, nil))
	t.Cleanup(func() {
		host.Close()
		store.Close()
		stores.Close()
		cfg.Close()
	})
	ctx := t.Context()
	secret, err := store.Secret(ctx)
	if err != nil {
		t.Fatal(err)
	}
	installation, err := store.Authority(ctx)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := s.Catalog(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	claims := link.Claims{ID: "grant-host", Room: "room-a", Home: "install:home", Authority: "install:home", Epoch: 1, Member: "default",
		Installation: installation, Profile: "default", Policy: catalog.Policy.Digest, Issued: now.UnixMilli(),
		Expires: now.Add(time.Hour).UnixMilli(), Horizon: now.Add(2 * time.Hour).UnixMilli()}
	token, err := link.Issue(secret, claims)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Reserve(ctx, claims.Guest()); err != nil {
		t.Fatal(err)
	}
	prompt := "/yolo"
	dispatch := link.Dispatch{Version: link.Version, Room: claims.Room, Name: "Team", Home: claims.Home, Authority: claims.Authority,
		Epoch: claims.Epoch, Member: claims.Member, Installation: claims.Installation, Profile: claims.Profile, Task: "task-a",
		Generation: 1, Source: 1, Prompt: prompt, PromptDigest: link.PromptDigest(prompt), Catalog: catalog.Digest,
		Policy: catalog.Policy.Digest}
	if _, _, err := s.Dispatch(ctx, cfg, token, dispatch.Key(), dispatch); err != nil {
		t.Fatal(err)
	}
	run := <-runs
	want := tools.BotID(claims.Room, claims.Authority)
	if run.Author.ID != want || !run.Author.Bot || !strings.HasPrefix(run.Text, prompt) {
		t.Fatalf("guest run ran %q as %+v, want %q as the bot %s", run.Text, run.Author, prompt, want)
	}
}
