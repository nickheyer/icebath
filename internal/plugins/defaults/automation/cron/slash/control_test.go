package slash

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	cronconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/pausing"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/server"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	skillpkg "github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// testCommands returns the /cron commands of a profile of the test's own with a session of a chat, the settings, the session's ID and
// the runner the scheduler runs on.
func testCommands(t *testing.T) (commands, *config.Config, string, *runner.Runner) {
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
	return commands{config: cfg, scheduler: scheduler, sessions: &stores.Registry}, cfg, sess.Id, rn
}

func TestNotepadSetPreservesValueWhenKeyAppearsInJobOrSet(t *testing.T) {
	c, cfg, _, _ := testCommands(t)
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
	c, cfg, sessionID, _ := testCommands(t)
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

// TestEditSetsThePinToolsetsFoldersReadsAndTriage verifies that /cron edit sets the model a job is pinned to and lifts the pin again,
// sets the toolsets (none for no toolsets, default to lift the restriction), the folders runs write without asking and the jobs whose
// answers each run reads, and sets the triage stage with its threshold and format, removed again with an empty rule.
func TestEditSetsThePinToolsetsFoldersReadsAndTriage(t *testing.T) {
	c, cfg, _, _ := testCommands(t)
	ctx := t.Context()
	scripts := runner.Scripts(cfg)
	if err := os.MkdirAll(scripts, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scripts, "feed"), []byte("#!/bin/sh\necho '[]'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	source, err := c.scheduler.Create(ctx, cfg, server.Spec{Name: new("Source"), Schedule: new("every 2h"), Prompt: new("Collect the news.")})
	if err != nil {
		t.Fatal(err)
	}
	job, err := c.scheduler.Create(ctx, cfg, server.Spec{Name: new("Digest"), Schedule: new("every 2h"), Prompt: new("Summarize the news.")})
	if err != nil {
		t.Fatal(err)
	}
	read := func() *server.Job {
		t.Helper()
		jobs, err := c.scheduler.List(cfg)
		if err != nil {
			t.Fatal(err)
		}
		found, err := server.Find(jobs, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	edit := func(line string) {
		t.Helper()
		if _, err := c.edit(ctx, &slash.Call{}, cfg, line); err != nil {
			t.Fatalf("/cron edit %s = %v", line, err)
		}
	}
	folder := t.TempDir()
	edit(`Digest toolsets=web,files writable=` + folder + ` reads=Source,self script=feed triage="only outages" triage_threshold=8 ` +
		`triage_format=json model=model-a provider=vendor-a`)
	got := read()
	if got.EnabledToolsets == nil || !slices.Equal(*got.EnabledToolsets, []string{"web", "files"}) {
		t.Errorf("toolsets = %v, want web and files", got.EnabledToolsets)
	}
	if !slices.Equal(got.Writable, []string{filepath.Clean(folder)}) {
		t.Errorf("writable folders = %v, want %s", got.Writable, folder)
	}
	if !slices.Equal(got.Reads(), []string{source.ID}) || !got.Continuity() {
		t.Errorf("reads %v with continuity %v, want %s and the job's own answer", got.Reads(), got.Continuity(), source.ID)
	}
	if got.Triage == nil || *got.Triage != (server.Triage{Criteria: "only outages", Threshold: 8, Format: server.TriageJSON}) {
		t.Errorf("triage = %+v, want only outages kept from 8 as json", got.Triage)
	}
	if !pausing.Pinned(got.Provider, got.Model) || got.Model != "model-a" || got.Provider != "vendor-a" {
		t.Errorf("pinned to %q on %q, want model-a on vendor-a", got.Model, got.Provider)
	}
	edit("Digest toolsets=none pinned=no")
	if got = read(); got.EnabledToolsets == nil || len(*got.EnabledToolsets) != 0 || pausing.Pinned(got.Provider, got.Model) {
		t.Errorf("after toolsets=none pinned=no the job has toolsets %v and pin %q on %q, want no toolsets and no pin",
			got.EnabledToolsets, got.Model, got.Provider)
	}
	if _, err := c.edit(ctx, &slash.Call{}, cfg, "Digest pinned=yes"); err == nil || !strings.Contains(err.Error(), "main model") {
		t.Errorf("pinning a job with no main model = %v, want it refused", err)
	}
	edit("Digest toolsets=default triage=")
	if got = read(); got.EnabledToolsets != nil || got.Triage != nil {
		t.Errorf("after toolsets=default triage= the job has toolsets %v and triage %+v, want the defaults and no triage",
			got.EnabledToolsets, got.Triage)
	}
}

// TestNotepadRenameMovesTheNote verifies that /cron notepad rename moves a note to its new key with its value, and refuses a key another
// note holds and a key the notepad does not have.
func TestNotepadRenameMovesTheNote(t *testing.T) {
	c, cfg, _, _ := testCommands(t)
	ctx := t.Context()
	job, err := c.scheduler.Create(ctx, cfg, server.Spec{Name: new("Digest"), Schedule: new("every 2h"), Prompt: new("Summarize.")})
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"Digest set style short", "Digest set audience team"} {
		if _, err := c.notepad(ctx, cfg, line); err != nil {
			t.Fatal(err)
		}
	}
	if said, err := c.notepad(ctx, cfg, "Digest rename style tone"); err != nil || !strings.Contains(said, "Renamed notepad key style") {
		t.Fatalf("/cron notepad rename = %q, %v, want the note renamed", said, err)
	}
	for _, line := range []string{"Digest rename tone audience", "Digest rename missing other"} {
		if _, err := c.notepad(ctx, cfg, line); err == nil {
			t.Errorf("/cron notepad %s succeeded, want it refused", line)
		}
	}
	entries, err := c.scheduler.Entries(ctx, cfg, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries["tone"].Value != "short" || entries["audience"].Value != "team" {
		t.Errorf("the notepad after the renames = %+v, want tone short and audience team", entries)
	}
}

// TestOutputsListAndShowTheSavedOutputs verifies that /cron outputs lists a job's saved outputs newest first and shows the one a number
// names, and refuses a number past the list.
func TestOutputsListAndShowTheSavedOutputs(t *testing.T) {
	c, cfg, _, _ := testCommands(t)
	ctx := t.Context()
	job, err := c.scheduler.Create(ctx, cfg, server.Spec{Name: new("Digest"), Schedule: new("every 2h"), Prompt: new("Summarize.")})
	if err != nil {
		t.Fatal(err)
	}
	if said, err := c.outputs(ctx, cfg, "Digest"); err != nil || !strings.Contains(said, "no saved output") {
		t.Errorf("/cron outputs before any run = %q, %v, want no saved output", said, err)
	}
	// Saved outputs are named after the time their run started.
	folder := filepath.Join(cfg.ProfileDir(cfg.Profile()), "cron", "output", job.ID)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"2026-12-01_09-00-00.md": "# Older run", "2026-12-02_09-00-00.md": "# Newer run"} {
		if err := os.WriteFile(filepath.Join(folder, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	said, err := c.outputs(ctx, cfg, "Digest")
	if err != nil || !strings.Contains(said, "1. ") || !strings.Contains(said, "2. ") {
		t.Fatalf("/cron outputs = %q, %v, want both outputs listed", said, err)
	}
	if newest, err := c.outputs(ctx, cfg, "Digest 1"); err != nil || newest != "# Newer run" {
		t.Errorf("/cron outputs Digest 1 = %q, %v, want the newer run", newest, err)
	}
	if oldest, err := c.outputs(ctx, cfg, "Digest 2"); err != nil || oldest != "# Older run" {
		t.Errorf("/cron outputs Digest 2 = %q, %v, want the older run", oldest, err)
	}
	if _, err := c.outputs(ctx, cfg, "Digest 3"); err == nil {
		t.Error("/cron outputs Digest 3 succeeded with two outputs, want it refused")
	}
}

// TestInboxListsAndMarksTheResults verifies that /cron inbox lists a result filed into the inbox as unread, and marks it read and unread
// again by its session.
func TestInboxListsAndMarksTheResults(t *testing.T) {
	c, cfg, session, _ := testCommands(t)
	ctx := t.Context()
	if said, err := c.inbox(ctx, cfg, ""); err != nil || !strings.Contains(said, "empty") {
		t.Errorf("/cron inbox with nothing filed = %q, %v, want it empty", said, err)
	}
	if err := c.scheduler.File(ctx, cfg, runner.Delivery{Session: session, Title: "Digest", Text: "Three items need you.",
		Source: server.Source, Origin: "job-a"}); err != nil {
		t.Fatal(err)
	}
	if said, err := c.inbox(ctx, cfg, ""); err != nil || !strings.Contains(said, "1 unread result") ||
		!strings.Contains(said, "Digest (unread)") || !strings.Contains(said, "Three items need you.") {
		t.Fatalf("/cron inbox after a result was filed = %q, %v, want it unread", said, err)
	}
	if _, err := c.inbox(ctx, cfg, "read "+session); err != nil {
		t.Fatal(err)
	}
	if said, err := c.inbox(ctx, cfg, ""); err != nil || !strings.Contains(said, "0 unread results") || !strings.Contains(said, "Digest (read)") {
		t.Errorf("/cron inbox after the result was read = %q, %v, want it read", said, err)
	}
	if _, err := c.inbox(ctx, cfg, "unread "+session); err != nil {
		t.Fatal(err)
	}
	if said, err := c.inbox(ctx, cfg, "5"); err != nil || !strings.Contains(said, "Digest (unread)") {
		t.Errorf("/cron inbox after the result was marked unread = %q, %v, want it unread", said, err)
	}
	if _, err := c.inbox(ctx, cfg, "read no-such-session"); err == nil || !strings.Contains(err.Error(), "not in the inbox") {
		t.Errorf("/cron inbox read of a session that is not filed = %v, want it refused", err)
	}
}

// TestIncidentsOfAJobCountItsFailedRuns verifies that /cron incidents for a job reports the failed runs the run ledger records for it.
func TestIncidentsOfAJobCountItsFailedRuns(t *testing.T) {
	c, cfg, _, rn := testCommands(t)
	ctx := t.Context()
	job, err := c.scheduler.Create(ctx, cfg, server.Spec{Name: new("Digest"), Schedule: new("every 2h"), Prompt: new("Summarize.")})
	if err != nil {
		t.Fatal(err)
	}
	if said, err := c.incidents(cfg, "Digest"); err != nil || said != "No incidents." {
		t.Errorf("/cron incidents before any failure = %q, %v, want no incidents", said, err)
	}
	for range 2 {
		if _, err := rn.Run(ctx, runner.Request{Profile: cfg.Profile(), Source: server.Source, Origin: job.ID, Title: "Failing run",
			Deliver: runner.Local, Failure: runner.Local, Unattended: true,
			Prepare: func(context.Context, *runner.Run) (string, *runner.Reply, error) {
				return "", &runner.Reply{Failure: "The script exited 2."}, nil
			}}); err != nil {
			t.Fatal(err)
		}
	}
	if said, err := c.incidents(cfg, "Digest"); err != nil || !strings.Contains(said, "The run ledger records 2 failed runs of Digest") {
		t.Errorf("/cron incidents after two failed runs = %q, %v, want the two failed runs counted", said, err)
	}
}
