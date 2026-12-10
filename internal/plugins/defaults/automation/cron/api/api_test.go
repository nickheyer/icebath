package api

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	cronconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/server"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// echo is a test runner that records received prompts.
type echo struct {
	mu    sync.Mutex
	asked []string
}

func (e *echo) Sources() []runner.Source { return nil }

func (e *echo) Drive(_ context.Context, run *runner.Run) (runner.Reply, error) {
	e.mu.Lock()
	e.asked = append(e.asked, run.Text)
	e.mu.Unlock()
	return runner.Reply{Session: run.Session, Text: "Nothing new today."}, nil
}

func (e *echo) Note(context.Context, string, string) error { return nil }
func (e *echo) Idle(string) bool                           { return true }

func (e *echo) heard() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.asked...)
}

// keeping creates an isolated test scheduler, profile config, and echo runner.
func keeping(t *testing.T) (jobs, *config.Config, *echo) {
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
	scheduler := server.New(cfg, rn, &skills.New(cfg, &toolset.Registry, nil, hk).Registry, &toolset.Registry)
	rn.Register(scheduler)
	agent := &echo{}
	rn.Register(agent)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		rn.Close()
		shells.Close()
		stores.Close()
		cfg.Close()
	})
	return jobs{scheduler: scheduler}, cfg, agent
}

func TestTheSchedulerKeepsTheJobsOfTheAPI(t *testing.T) {
	keeper, cfg, agent := keeping(t)
	ctx := t.Context()
	text := func(s string) *string { return &s }
	job := func(made any, err error) *server.Job {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return made.(*server.Job)
	}
	// API-created jobs run on schedule and default delivery to local file output.
	made := job(keeper.Create(ctx, cfg, jobSpec{Name: text("Morning brief"), Schedule: text("every 2h"), Prompt: text("Tell me the news.")}))
	if made.ID == "" || made.Name != "Morning brief" || made.Deliver != runner.Local || !made.Enabled || made.NextRunAt.IsZero() {
		t.Fatalf("unexpected created job: %+v", made)
	}
	told, _ := json.Marshal(made)
	for _, field := range []string{`"id":"` + made.ID + `"`, `"name":"Morning brief"`, `"prompt":"Tell me the news."`, `"enabled":true`, `"deliver":"local"`} {
		if !strings.Contains(string(told), field) {
			t.Errorf("serialized job %s missing %s", told, field)
		}
	}
	if got := job(keeper.Get(ctx, cfg, made.ID)); got.Name != "Morning brief" {
		t.Errorf("Get returned %+v", got)
	}
	// Jobs created paused do not run and appear only when include_disabled is true.
	asleep := job(keeper.Create(ctx, cfg, jobSpec{Name: text("Asleep"), Schedule: text("every 3h"), Prompt: text("Wait."), Enabled: new(bool),
		PausedReason: "not yet", Deliver: text(" local "), Skills: &[]string{"news", "news"}, Repeat: new(3)}))
	if asleep.Enabled || asleep.PausedReason != "not yet" || asleep.Deliver != runner.Local || strings.Join(asleep.Skills, ",") != "news" ||
		asleep.Repeat.Times == nil || *asleep.Repeat.Times != 3 {
		t.Errorf("unexpected paused job: %+v", asleep)
	}
	if running, _ := keeper.List(ctx, cfg, false); len(running) != 1 || running[0].ID != made.ID {
		t.Errorf("active jobs = %v", running)
	}
	if every, _ := keeper.List(ctx, cfg, true); len(every) != 2 {
		t.Errorf("all jobs = %v", every)
	}
	// Updating, pausing, and resuming by ID updates NextRunAt when the schedule changes.
	off, on := false, true
	if changed := job(keeper.Update(ctx, cfg, made.ID, jobSpec{Name: text("Evening brief"), Schedule: text("every 4h"), Enabled: &off})); changed.Name != "Evening brief" || changed.Enabled || changed.State != server.Paused || !changed.NextRunAt.After(made.NextRunAt) {
		t.Errorf("updated and paused job = %+v", changed)
	}
	if running, _ := keeper.List(ctx, cfg, false); len(running) != 0 {
		t.Errorf("active jobs after pausing = %v", running)
	}
	if resumed := job(keeper.Update(ctx, cfg, made.ID, jobSpec{Enabled: &on})); !resumed.Enabled || resumed.NextRunAt.IsZero() {
		t.Errorf("resumed job via Update = %+v", resumed)
	}
	if paused := job(keeper.Pause(ctx, cfg, made.ID, "on holiday")); paused.Enabled || paused.PausedReason != "on holiday" {
		t.Errorf("paused job = %+v", paused)
	}
	if resumed := job(keeper.Resume(ctx, cfg, made.ID)); !resumed.Enabled || resumed.PausedReason != "" {
		t.Errorf("resumed job = %+v", resumed)
	}
	if _, err := keeper.Update(ctx, cfg, made.ID, jobSpec{Schedule: text("whenever")}); err == nil || errors.Is(err, errNoJob) {
		t.Errorf("invalid schedule returned %v", err)
	}
	// Running now appends extra prompt context for that execution only.
	if _, err := keeper.Run(ctx, cfg, made.ID, "Only the headlines."); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if got := job(keeper.Get(ctx, cfg, made.ID)); got.LastStatus != "" {
			if got.LastStatus != "ok" || got.LastRunAt.IsZero() {
				t.Errorf("completed job = %+v", got)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("job did not complete before timeout")
		}
	}
	if asked := agent.heard(); len(asked) != 1 || !strings.Contains(asked[0], "Tell me the news.") || !strings.Contains(asked[0], "Only the headlines.") {
		t.Errorf("runner prompts = %q", asked)
	}
	// Missing or deleted job IDs return errNoJob across all operations.
	for what, err := range map[string]error{"get": second(keeper.Get(ctx, cfg, "nothing")), "update": second(keeper.Update(ctx, cfg, "nothing", jobSpec{})),
		"pause": second(keeper.Pause(ctx, cfg, "nothing", "")), "resume": second(keeper.Resume(ctx, cfg, "nothing")),
		"run": second(keeper.Run(ctx, cfg, "nothing", "")), "delete": keeper.Delete(ctx, cfg, "nothing"),
		// Job names are not accepted in place of job IDs by the API.
		"get by name": second(keeper.Get(ctx, cfg, "Evening brief"))} {
		if !errors.Is(err, errNoJob) {
			t.Errorf("%s on missing job returned %v, want errNoJob", what, err)
		}
	}
	if err := keeper.Delete(ctx, cfg, made.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := keeper.Get(ctx, cfg, made.ID); !errors.Is(err, errNoJob) {
		t.Errorf("Get on deleted job returned %v, want errNoJob", err)
	}
}

func second(_ any, err error) error { return err }
