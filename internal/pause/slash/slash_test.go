package slash

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/pause"
	pauseconfig "github.com/lotekrelay/icebath/v2/internal/pause/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// TestASenderWhoMayNotLowerAProtectionDoesNotLiftTheEmergencyStop verifies that /unpause, and /pause with each of the words that lift
// the stop, leave the emergency stop in force for a sender who may not lower a protection (tools.GuardOf): a client icebath cannot
// verify, and a chat sender in a chat where the stop may be used from chats; while the person at an icebath window lifts it.
func TestASenderWhoMayNotLowerAProtectionDoesNotLiftTheEmergencyStop(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	stops := pause.New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	settings := cfg.In("default")
	if err := settings.Set(pauseconfig.Chats, true); err != nil {
		t.Fatal(err)
	}
	c := commands{pause: stops, config: cfg}
	ctx := context.Background()
	if _, _, _, err := stops.Engage(ctx, "", "you in your icebath client", "an incident"); err != nil {
		t.Fatal(err)
	}
	const why = "This session answers everyone in this chat, so a protection cannot be turned off for all of them from here."
	callers := map[string]struct {
		ctx      context.Context
		platform string
	}{
		"a client icebath cannot verify": {tools.WithGuard(ctx, "icebath cannot verify that you started this client."), "tui"},
		"a chat sender in a shared chat": {tools.WithGuard(tools.WithAuthor(ctx, tools.Author{ID: "user-a", Name: "User A"}), why), "chatapp-a"},
	}
	for who, caller := range callers {
		lines := map[string]func() (string, error){
			"/unpause": func() (string, error) {
				return c.lift(caller.ctx, &slash.Call{Platform: caller.platform, Config: settings})
			},
		}
		for _, word := range lifting {
			lines["/pause "+strings.ToUpper(word)] = func() (string, error) {
				return c.engage(caller.ctx, &slash.Call{Platform: caller.platform, Config: settings, Argument: strings.ToUpper(word)})
			}
		}
		for line, run := range lines {
			said, err := run()
			if err == nil || !strings.Contains(err.Error(), "/unpause lifts the emergency stop, so it was not run.") ||
				!strings.Contains(err.Error(), tools.GuardOf(caller.ctx)) {
				t.Errorf("%s from %s = %q, %v, want it refused with the guard", line, who, said, err)
			}
			if _, held := stops.Paused("default"); !held {
				t.Fatalf("%s from %s lifted the emergency stop", line, who)
			}
		}
	}
	if said, err := c.lift(ctx, &slash.Call{Platform: "tui", Config: settings}); err != nil {
		t.Fatalf("/unpause at an icebath window = %q, %v, want the stop lifted", said, err)
	}
	if _, held := stops.Paused("default"); held {
		t.Fatal("/unpause at an icebath window left the emergency stop in force")
	}
}
