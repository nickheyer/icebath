package slash

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	cronconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/server"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	skillpkg "github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

func testCommands(t *testing.T) (commands, *config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	stores := sessions.New(cfg, nil)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&stores.Registry, cfg)
	hk := hooks.New(cfg)
	shells := terminal.New(cfg, hk)
	toolset := tools.New(cfg, hk)
	rn := runner.New(cfg, &toolset.Registry, &stores.Registry, shells)
	cronconfig.Register(cfg, rn)
	scheduler := server.New(cfg, rn, &skillpkg.New(cfg, &toolset.Registry, nil, hk).Registry, &toolset.Registry)
	rn.Register(scheduler)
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
	sess, err := store.Create(t.Context(), &sessionsv1.Session{Profile: cfg.Profile(), Source: "telegram", Title: "Chat"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		rn.Close()
		shells.Close()
		stores.Close()
		cfg.Close()
	})
	return commands{config: cfg, scheduler: scheduler, sessions: &stores.Registry}, cfg, sess.Id
}

func TestNotepadSetPreservesValueWhenKeyAppearsInJobOrSet(t *testing.T) {
	c, cfg, _ := testCommands(t)
	ctx := t.Context()
	job, err := c.scheduler.Create(ctx, cfg, server.Spec{
		Name:     new("my-set-job"),
		Schedule: new("every 2h"),
		Prompt:   new("Check status."),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.notepad(ctx, cfg, "my-set-job set set hello   world"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.notepad(ctx, cfg, "my-set-job set e  keep  spaces "); err != nil {
		t.Fatal(err)
	}
	if _, err := c.notepad(ctx, cfg, "my-set-job set job   value-with-job "); err != nil {
		t.Fatal(err)
	}
	entries, err := c.scheduler.Entries(ctx, cfg, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"set": "hello   world",
		"e":   "keep  spaces",
		"job": "value-with-job",
	} {
		if got := entries[key].Value; got != want {
			t.Errorf("entries[%q] = %q, want %q", key, got, want)
		}
	}
}

func TestBlueprintWithValuesBindsChatterAuthorAndPlace(t *testing.T) {
	c, cfg, sessionID := testCommands(t)
	author := tools.Author{ID: "chat-user-9", Name: "Bob"}
	ctx := tools.WithAuthor(context.Background(), author)
	if _, err := c.blueprint(ctx, &slash.Call{
		SessionID: sessionID,
		Platform:  "telegram",
		Argument:  "morning-brief time=08:00",
	}); err != nil {
		t.Fatal(err)
	}
	jobs, err := c.scheduler.List(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 {
		t.Fatalf("len(jobs) = %d, want 1", len(jobs))
	}
	if jobs[0].Author == nil || jobs[0].Author.ID != author.ID {
		t.Errorf("job.Author = %+v, want ID %q", jobs[0].Author, author.ID)
	}
	if jobs[0].Place != "telegram" {
		t.Errorf("job.Place = %q, want telegram", jobs[0].Place)
	}
	if jobs[0].Origin == nil || jobs[0].Origin.Session != sessionID {
		t.Errorf("job.Origin = %+v, want session %q", jobs[0].Origin, sessionID)
	}
}
