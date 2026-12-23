package api

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	cronconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/server"
	crontools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/tools"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// echo is a test runner that records received prompts and run requests.
type echo struct {
	mu    sync.Mutex
	asked []string
	runs  []*runner.Run
	onRun func(ctx context.Context, run *runner.Run)
	// refused holds, by session, why the chat of that session no longer accepts anyone.
	refused map[string]string
}

func (e *echo) Sources() []runner.Source { return nil }

func (e *echo) Drive(ctx context.Context, run *runner.Run) (runner.Reply, error) {
	e.mu.Lock()
	e.asked = append(e.asked, run.Text)
	e.runs = append(e.runs, run)
	onRun := e.onRun
	e.mu.Unlock()
	if onRun != nil {
		onRun(ctx, run)
	}
	return runner.Reply{Session: run.Session, Text: "Nothing new today."}, nil
}

// Refuses answers as the chat app a session is linked to would (runner.Sender).
func (e *echo) Refuses(_ context.Context, _ *config.Config, session string, _ tools.Author) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.refused[session]
}

// refuse makes the chat of session refuse everyone with why, or accept them again when why is "".
func (e *echo) refuse(session, why string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.refused == nil {
		e.refused = map[string]string{}
	}
	e.refused[session] = why
}

func (e *echo) Note(context.Context, string, string) error { return nil }
func (e *echo) Idle(string) bool                           { return true }

func (e *echo) heard() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.asked...)
}

func (e *echo) seenRuns() []*runner.Run {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]*runner.Run(nil), e.runs...)
}

// keeping creates an isolated test scheduler, profile config, and echo runner.
func keeping(t *testing.T) (jobs, *config.Config, *echo) {
	t.Helper()
	keeper, cfg, agent, _, _ := keepingHarness(t)
	return keeper, cfg, agent
}

func keepingHarness(t *testing.T) (jobs, *config.Config, *echo, *sessions.Registry, *tools.Registry) {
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
	crontools.Register(&toolset.Registry, scheduler)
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
	return jobs{scheduler: scheduler}, cfg, agent, &stores.Registry, &toolset.Registry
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

type surfaceTools struct{}

func (surfaceTools) Tools() []tools.Def {
	return []tools.Def{
		{Name: "local_only", Toolset: "local_only", Handler: func(context.Context, *tools.Call) string { return "ok" }},
		{Name: "chat_safe", Toolset: "chat_safe", Handler: func(context.Context, *tools.Call) string { return "ok" }},
	}
}

func (surfaceTools) Bundles() []tools.Bundle {
	return []tools.Bundle{
		{Surface: server.Source, Toolset: tools.Every, Open: true},
		{Surface: "telegram", Toolset: "chat_safe", Adds: []string{"cronjob"}},
	}
}

func TestInboxFilingMarksNewAndRefiledSessionsUnread(t *testing.T) {
	keeper, cfg, _, stores, _ := keepingHarness(t)
	ctx := t.Context()
	store, err := stores.Of(cfg)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := store.Create(ctx, &sessionsv1.Session{Profile: cfg.Profile(), Source: server.Source, Title: "Cron run"})
	if err != nil {
		t.Fatal(err)
	}
	if err := keeper.scheduler.File(ctx, cfg, runner.Delivery{
		Session: sess.Id, Source: server.Source, Origin: "job-1", Title: "Morning", Text: "First result",
	}); err != nil {
		t.Fatal(err)
	}
	page, err := keeper.scheduler.Inbox(ctx, cfg, 10)
	if err != nil {
		t.Fatal(err)
	}
	if page.Unread != 1 || len(page.Items) != 1 || !page.Items[0].Unread() {
		t.Fatalf("after first File: page=%+v, want Unread=1 and item unread", page)
	}
	if _, err := keeper.scheduler.MarkInbox(ctx, cfg, sess.Id, true); err != nil {
		t.Fatal(err)
	}
	page, err = keeper.scheduler.Inbox(ctx, cfg, 10)
	if err != nil {
		t.Fatal(err)
	}
	if page.Unread != 0 || len(page.Items) != 1 || page.Items[0].Unread() {
		t.Fatalf("after MarkInbox read: page=%+v, want Unread=0 and item read", page)
	}
	if err := keeper.scheduler.File(ctx, cfg, runner.Delivery{
		Session: sess.Id, Source: server.Source, Origin: "job-1", Title: "Morning", Text: "Second result",
	}); err != nil {
		t.Fatal(err)
	}
	page, err = keeper.scheduler.Inbox(ctx, cfg, 10)
	if err != nil {
		t.Fatal(err)
	}
	if page.Unread != 1 || len(page.Items) != 1 || !page.Items[0].Unread() || page.Items[0].Preview != "Second result" {
		t.Fatalf("after re-File: page=%+v, want Unread=1, item unread, and updated preview", page)
	}
}

func TestScheduledCronjobRunInheritsCreatorLimits(t *testing.T) {
	keeper, cfg, agent, stores, toolset := keepingHarness(t)
	toolset.Register(surfaceTools{})
	if err := cfg.Set(cronconfig.AgentScheduling, true); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	store, err := stores.Of(cfg)
	if err != nil {
		t.Fatal(err)
	}
	schedule := "every 2h"
	localPrompt := "Run local check."
	chatPrompt := "Trigger local job."
	deliver := runner.Local
	localJob, err := keeper.scheduler.Create(ctx, cfg, server.Spec{
		Name: new("Local job"), Schedule: &schedule, Prompt: &localPrompt, Deliver: &deliver,
	})
	if err != nil {
		t.Fatal(err)
	}
	chatJob, err := keeper.scheduler.Create(ctx, cfg, server.Spec{
		Name: new("Chat job"), Schedule: &schedule, Prompt: &chatPrompt, Deliver: &deliver,
		Author: &tools.Author{ID: "chat-user-1", Name: "Alice"}, Place: "telegram",
	})
	if err != nil {
		t.Fatal(err)
	}
	var toolOut string
	var toolMu sync.Mutex
	agent.mu.Lock()
	agent.onRun = func(runCtx context.Context, run *runner.Run) {
		if run.Origin != chatJob.ID {
			return
		}
		// The run works in a session of its own, as an agent's does, which is how the tool call finds the job behind it.
		made, err := store.Create(runCtx, &sessionsv1.Session{Profile: cfg.Profile(), Source: server.Source, Title: "Chat job run"})
		if err != nil {
			t.Error(err)
			return
		}
		run.In(made.GetId())
		res := toolset.Invoke(runCtx, &tools.Call{
			Name:      crontools.Name,
			SessionID: made.GetId(),
			Args:      map[string]any{"action": "run", "job_id": localJob.ID, "prompt": "injected instruction"},
			Env:       &tools.Env{Config: cfg, Platform: "cron", Author: run.Author},
		})
		toolMu.Lock()
		toolOut = res
		toolMu.Unlock()
	}
	agent.mu.Unlock()

	if err := keeper.scheduler.Fire(ctx, cfg, chatJob.ID, ""); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		got, err := keeper.Get(ctx, cfg, localJob.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.LastStatus != "" {
			break
		}
		if time.Now().After(deadline) {
			toolMu.Lock()
			out := toolOut
			toolMu.Unlock()
			t.Fatalf("localJob did not finish before timeout (toolOut=%q)", out)
		}
	}
	var localRun *runner.Run
	for _, r := range agent.seenRuns() {
		if r.Origin == localJob.ID {
			localRun = r
			break
		}
	}
	if localRun == nil {
		t.Fatal("expected localJob run to execute")
	}
	if localRun.Author.ID != "chat-user-1" {
		t.Errorf("localRun.Author = %+v, want ID chat-user-1", localRun.Author)
	}
	if !localRun.Restricted {
		t.Errorf("localRun.Restricted = false, want true")
	}
	if !slices.Contains(localRun.Toolsets, "chat_safe") || slices.Contains(localRun.Toolsets, "local_only") {
		t.Errorf("localRun.Toolsets = %v, want chat_safe without local_only", localRun.Toolsets)
	}
}

// TestARunForAChatUserNeverStartsOnceTheirChatRefusesThem verifies that a run acting for a chat user is refused once the chat they
// asked from no longer accepts them, whoever the job belongs to: a run they started with context of their own, and a run that a
// scheduled run of their own job started for them after the chat turned them away.
func TestARunForAChatUserNeverStartsOnceTheirChatRefusesThem(t *testing.T) {
	keeper, cfg, agent, stores, toolset := keepingHarness(t)
	toolset.Register(surfaceTools{})
	if err := cfg.Set(cronconfig.AgentScheduling, true); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	store, err := stores.Of(cfg)
	if err != nil {
		t.Fatal(err)
	}
	schedule, deliver := "every 2h", runner.Local
	localPrompt, chatPrompt := "Run local check.", "Trigger local job."
	alice := &tools.Author{ID: "chat-user-1", Name: "Alice"}
	const chat, refusal = "chat-1", "Alice may no longer write in that chat."
	created := func(spec server.Spec) *server.Job {
		t.Helper()
		spec.Schedule, spec.Deliver = &schedule, &deliver
		job, err := keeper.scheduler.Create(ctx, cfg, spec)
		if err != nil {
			t.Fatal(err)
		}
		return job
	}
	first := created(server.Spec{Name: new("First local job"), Prompt: &localPrompt})
	second := created(server.Spec{Name: new("Second local job"), Prompt: &localPrompt})
	chatJob := created(server.Spec{Name: new("Chat job"), Prompt: &chatPrompt, Author: alice, Place: "telegram", Asked: chat})
	// refusedRun waits for the job's run to be booked and checks that it was refused with the chat's reason before the agent saw it.
	refusedRun := func(what string, job *server.Job) {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			got, err := keeper.Get(ctx, cfg, job.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.LastStatus != "" {
				if got.LastStatus != "error" || !strings.Contains(got.LastError, refusal) {
					t.Fatalf("%s: last status %q, error %q, want an error saying %q", what, got.LastStatus, got.LastError, refusal)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: the run was never booked", what)
			}
		}
		for _, run := range agent.seenRuns() {
			if run.Origin == job.ID {
				t.Fatalf("%s: the agent was given the run", what)
			}
		}
	}

	agent.refuse(chat, refusal)
	if err := keeper.scheduler.FireReporting(ctx, cfg, first.ID, "Look at the inbox too.", "", alice, "telegram", chat); err != nil {
		t.Fatal(err)
	}
	refusedRun("a run the refused chat user started", first)

	// The chat accepts Alice while her job's run starts and turns her away before that run starts another job for her.
	agent.refuse(chat, "")
	agent.mu.Lock()
	agent.onRun = func(runCtx context.Context, run *runner.Run) {
		if run.Origin != chatJob.ID {
			return
		}
		made, err := store.Create(runCtx, &sessionsv1.Session{Profile: cfg.Profile(), Source: server.Source, Title: "Chat job run"})
		if err != nil {
			t.Error(err)
			return
		}
		run.In(made.GetId())
		agent.refuse(chat, refusal)
		toolset.Invoke(runCtx, &tools.Call{Name: crontools.Name, SessionID: made.GetId(),
			Args: map[string]any{"action": "run", "job_id": second.ID, "prompt": "Look at the inbox too."},
			Env:  &tools.Env{Config: cfg, Platform: "cron", Author: run.Author}})
	}
	agent.mu.Unlock()
	if err := keeper.scheduler.Fire(ctx, cfg, chatJob.ID, ""); err != nil {
		t.Fatal(err)
	}
	refusedRun("a run a scheduled run started for the refused chat user", second)

	// Another chat user with access cannot bypass the refusal on a job created by a chat user who lost access.
	bob := &tools.Author{ID: "chat-user-2", Name: "Bob"}
	thirdChatJob := created(server.Spec{Name: new("Refused creator job"), Prompt: &chatPrompt, Author: alice, Place: "telegram", Asked: chat})
	if err := keeper.scheduler.FireReporting(ctx, cfg, thirdChatJob.ID, "Run with extra context.", "", bob, "telegram", "chat-2"); err != nil {
		t.Fatal(err)
	}
	refusedRun("a run started by another user for a job whose creator lost access", thirdChatJob)
}

// TestValidJobIDAgreesWithTheIDPattern verifies that validJobID accepts exactly the IDs the pattern ^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$ accepts.
func TestValidJobIDAgreesWithTheIDPattern(t *testing.T) {
	pattern := regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	ids := []string{"", "a", "Z", "0", "_", "-", "a_", "a-", "_a", "-a", "job-1_A", "a/b", "../x", "a b", "a.b", "a\n", "\na", "é", "aé",
		"a\x00", strings.Repeat("a", 63), strings.Repeat("a", 64), strings.Repeat("a", 65), "a" + strings.Repeat("-", 63),
		"a" + strings.Repeat("_", 64), "0123456789abcdef0123456789abcdef"}
	for c := range 256 {
		ids = append(ids, string(rune(c)), "a"+string([]byte{byte(c)}), string([]byte{byte(c)}))
	}
	for _, id := range ids {
		if got, want := validJobID(id), pattern.MatchString(id); got != want {
			t.Errorf("validJobID(%q) = %v, want %v", id, got, want)
		}
	}
}
