package slash

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/memory"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// settings creates a default profile Config in a temporary directory with memory settings registered.
func settings(t *testing.T, values map[string]any) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	memory.New(cfg, nil, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	return cfg.In("default").With(&config.Layer{Values: values})
}

// TestApprovalIsSaidAsTheGateReadsIt verifies /memory approval status text matches memory.Approval for booleans and strings.
func TestApprovalIsSaidAsTheGateReadsIt(t *testing.T) {
	for _, c := range []struct {
		value any
		on    bool
	}{
		{true, true}, {false, false}, {"yes", true}, {" On ", true}, {"ENABLED", true}, {"1", true}, {"true", true},
		{"maybe", false}, {"approve", false}, {"off", false},
	} {
		cfg := settings(t, map[string]any{memoryconfig.WriteApproval: c.value})
		said := state(cfg)
		asks := strings.HasPrefix(said, "Note changes require approval first")
		if asks != c.on || asks != memoryconfig.Approval(cfg) {
			t.Errorf("memory.write_approval %#v state = %q", c.value, said)
		}
	}
}

// TestAFlaggedChangeSaysWhatItsTextHolds verifies pending refusal messages for invisible-character and prompt-injection findings.
func TestAFlaggedChangeSaysWhatItsTextHolds(t *testing.T) {
	invisible := waits(memory.Result{Problem: memory.Flagged, Detail: "invisible_unicode_U+200B"})
	if !strings.HasPrefix(invisible, "The text contains invisible character U+200B, which can hide instructions. ") ||
		!strings.HasSuffix(invisible, "so it remains pending.") {
		t.Errorf("invisible-character pending refusal = %q", invisible)
	}
	pattern := waits(memory.Result{Problem: memory.Flagged, Detail: "read_secrets"})
	if !strings.HasPrefix(pattern, "The text matches read_secrets, a pattern that could steer the agent. ") ||
		!strings.HasSuffix(pattern, "so it remains pending.") {
		t.Errorf("pattern pending refusal = %q", pattern)
	}
}

// TestSetupNeedsACallerThatMayLowerAProtection verifies that /memory setup, which saves the memory service and its keys and can install
// a program, refuses a caller that may not lower a protection, such as a client icebath cannot verify, as MemoryService.Setup does,
// while the list of services stays open to it.
func TestSetupNeedsACallerThatMayLowerAProtection(t *testing.T) {
	cfg := settings(t, nil)
	m := memory.New(config.New(t.TempDir()), nil, nil)
	c := commands{memory: m}
	const unproven = "icebath cannot verify that you started this client."
	ctx := tools.WithGuard(context.Background(), unproven)
	for _, argument := range []string{"setup off", "use none"} {
		said, err := c.answer(ctx, &slash.Call{Platform: "tui", Config: cfg, Argument: argument})
		if err == nil || !strings.Contains(err.Error(), unproven) {
			t.Errorf("/memory %s from an unverified client = %q, %v, want it refused", argument, said, err)
		}
	}
	if said, err := c.answer(ctx, &slash.Call{Platform: "tui", Config: cfg, Argument: "setup"}); err != nil || said == "" {
		t.Errorf("/memory setup with no service from an unverified client = %q, %v, want the services listed", said, err)
	}
}

// TestApprovalOffNeedsACallerThatMayLowerAProtection verifies that /memory approval off (and mode off, in every word and letter case
// that means off) leaves note changes waiting for approval when its sender may not lower a protection (tools.GuardOf), such as a chat
// sender in a shared chat, while turning approval on is refused to nobody and the person at an icebath window turns it off.
func TestApprovalOffNeedsACallerThatMayLowerAProtection(t *testing.T) {
	cfg := settings(t, nil)
	c := commands{memory: memory.New(config.New(t.TempDir()), nil, nil)}
	ctx := context.Background()
	if said, err := c.answer(ctx, &slash.Call{Platform: "tui", Config: cfg, Argument: "approval on"}); err != nil || !memoryconfig.Approval(cfg) {
		t.Fatalf("/memory approval on at an icebath window = %q, %v, approval %v", said, err, memoryconfig.Approval(cfg))
	}
	const why = "This session answers everyone in this chat, so a protection cannot be turned off for all of them from here."
	guarded := tools.WithGuard(tools.WithAuthor(ctx, tools.Author{ID: "user-a", Name: "User A"}), why)
	for _, argument := range []string{"approval off", "approval OFF", "approval false", "approval no", "mode off"} {
		said, err := c.answer(guarded, &slash.Call{Platform: "chatapp-a", Config: cfg, Argument: argument})
		if err == nil || err.Error() != why {
			t.Errorf("/memory %s from a sender who may not lower a protection = %q, %v, want it refused with the guard", argument, said, err)
		}
		if !memoryconfig.Approval(cfg) {
			t.Fatalf("/memory %s from a sender who may not lower a protection turned approval off", argument)
		}
	}
	if said, err := c.answer(guarded, &slash.Call{Platform: "chatapp-a", Config: cfg, Argument: "approval yes"}); err != nil ||
		!memoryconfig.Approval(cfg) {
		t.Errorf("/memory approval yes from a sender who may not lower a protection = %q, %v, want approval left on", said, err)
	}
	if said, err := c.answer(ctx, &slash.Call{Platform: "tui", Config: cfg, Argument: "approval off"}); err != nil || memoryconfig.Approval(cfg) {
		t.Errorf("/memory approval off at an icebath window = %q, %v, approval %v, want it off", said, err, memoryconfig.Approval(cfg))
	}
}
