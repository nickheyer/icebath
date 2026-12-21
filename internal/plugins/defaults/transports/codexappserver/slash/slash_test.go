package slash

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// TestASenderWhoMayNotLowerAProtectionDoesNotTurnTheCodexAppOn verifies that /codex on, for the profile and for this session only, in any
// letter case, is refused to a sender who may not lower a protection (tools.GuardOf) before anything is switched, while /codex off and
// the person at an icebath window reach the switch itself, which here stops only because the session has no provider yet.
func TestASenderWhoMayNotLowerAProtectionDoesNotTurnTheCodexAppOn(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	c := commands{providers: &provider.Registry{}}
	const noProvider = "This session does not have an active provider yet."
	const why = "This session answers everyone in this chat, so a protection cannot be turned off for all of them from here."
	ctx := context.Background()
	guarded := tools.WithGuard(tools.WithAuthor(ctx, tools.Author{ID: "user-a", Name: "User A"}), why)
	run := func(ctx context.Context, argument string) (string, error) {
		platform := "tui"
		if tools.AuthorOf(ctx) != (tools.Author{}) {
			platform = "chatapp-a"
		}
		return c.run(ctx, &slash.Call{SessionID: "session-a", Platform: platform, Config: cfg.In("default"), Argument: argument})
	}
	for _, argument := range []string{"on", "ON", "on here", "On HERE"} {
		if said, err := run(guarded, argument); err == nil || err.Error() != why {
			t.Errorf("/codex %s from a sender who may not lower a protection = %q, %v, want it refused with the guard", argument, said, err)
		}
		if said, err := run(ctx, argument); err == nil || !strings.Contains(err.Error(), noProvider) {
			t.Errorf("/codex %s at an icebath window = %q, %v, want it to reach the switch", argument, said, err)
		}
	}
	for _, argument := range []string{"off", "off here"} {
		if said, err := run(guarded, argument); err == nil || !strings.Contains(err.Error(), noProvider) {
			t.Errorf("/codex %s from a sender who may not lower a protection = %q, %v, want it to reach the switch", argument, said, err)
		}
	}
}
