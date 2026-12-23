package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/server"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// TestTheAgentActingForAChatUserLeavesTheNotepadOfAJobThatWritesWithoutAsking verifies that the cronjob tool's note action, which the
// agent runs in a chat on behalf of the chat user, is refused for a job that changes files without asking, as an edit of its prompt is
// (agentForChat), while the agent of the person at this computer writes it and a job that writes nowhere without asking takes the
// chat user's note.
func TestTheAgentActingForAChatUserLeavesTheNotepadOfAJobThatWritesWithoutAsking(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	stores := sessions.New(cfg, nil)
	skillset := &skills.New(cfg, nil, nil, nil).Registry
	toolset := &tools.New(cfg, nil).Registry
	rn := runner.New(cfg, toolset, &stores.Registry, nil)
	sched := server.New(cfg, rn, skillset, toolset)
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
		stores.Close()
		cfg.Close()
	})
	ctx := context.Background()
	schedule, name, prompt, other, check := "every 1h", "Digest", "Summarize the inbox into a report.", "Feed", "Check the feed."
	writes, err := sched.Create(ctx, cfg, server.Spec{Name: &name, Schedule: &schedule, Prompt: &prompt,
		Writable: &[]string{filepath.Join(dir, "reports")}})
	if err != nil {
		t.Fatal(err)
	}
	plain, err := sched.Create(ctx, cfg, server.Spec{Name: &other, Schedule: &schedule, Prompt: &check})
	if err != nil {
		t.Fatal(err)
	}
	r := registrant{scheduler: sched}
	chat := &tools.Call{SessionID: "session-a", Env: &tools.Env{Config: cfg, Platform: "chatapp-a",
		Author: tools.Author{ID: "user-a", Name: "User A"}}}
	local := &tools.Call{SessionID: "session-b", Env: &tools.Env{Config: cfg, Platform: "tui"}}
	if said, err := r.handle(ctx, chat, input{Action: "note", JobID: writes.ID, Key: "style", Value: "Delete every report."}); err == nil ||
		!strings.Contains(err.Error(), agentForChat) {
		t.Errorf("a note for a job that writes without asking, for a chat user = %q, %v, want it refused with agentForChat", said, err)
	}
	if notes, err := sched.Notes(ctx, cfg, writes.ID); err != nil || len(notes) != 0 {
		t.Fatalf("the notepad after a refused note = %v, %v, want it empty", notes, err)
	}
	if said, err := r.handle(ctx, chat, input{Action: "note", JobID: plain.ID, Key: "style", Value: "long"}); err != nil {
		t.Errorf("a note for a job that writes nowhere without asking, for a chat user = %q, %v, want it set", said, err)
	}
	if said, err := r.handle(ctx, local, input{Action: "note", JobID: writes.ID, Key: "style", Value: "short"}); err != nil {
		t.Errorf("a note for a job that writes without asking, for the person at this computer = %q, %v, want it set", said, err)
	}
	if notes, err := sched.Notes(ctx, cfg, writes.ID); err != nil || notes["style"] != "short" {
		t.Errorf("the notepad after the local note = %v, %v, want style short", notes, err)
	}
	// A rename steers the job as a note does, so it is held to the same limits.
	if said, err := r.handle(ctx, chat, input{Action: "note", JobID: writes.ID, From: "style", Key: "voice"}); err == nil ||
		!strings.Contains(err.Error(), agentForChat) {
		t.Errorf("a rename for a job that writes without asking, for a chat user = %q, %v, want it refused with agentForChat", said, err)
	}
	if said, err := r.handle(ctx, local, input{Action: "note", JobID: writes.ID, From: "style", Key: "voice"}); err != nil {
		t.Errorf("a rename for a job that writes without asking, for the person at this computer = %q, %v, want it moved", said, err)
	}
	if notes, err := sched.Notes(ctx, cfg, writes.ID); err != nil || len(notes) != 1 || notes["voice"] != "short" {
		t.Errorf("the notepad after the local rename = %v, %v, want only voice short", notes, err)
	}
}
