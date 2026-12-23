package slash

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// TestConfirmAndRefuseAreKeptFromACallerWhoMayNotLowerAProtection verifies that /confirm and /refuse, which answer the requests a
// client icebath cannot verify waits on, are refused to a caller who may not lower a protection (tools.GuardOf, which Agent.Command
// sets from server.Held for such a client) whether it lists the requests or answers one by code, and to a chat sender, while the person
// at an icebath window reaches the list and the lookup of a code.
func TestConfirmAndRefuseAreKeptFromACallerWhoMayNotLowerAProtection(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	c := commands{server: server.New(cfg)}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	settings := cfg.In("default")
	const unproven = "icebath cannot verify that you started this client."
	guarded := tools.WithGuard(context.Background(), unproven)
	for _, argument := range []string{"", "ABC123"} {
		for name, run := range map[string]func(context.Context, *slash.Call) (string, error){"confirm": c.confirm, "refuse": c.refuse} {
			said, err := run(guarded, &slash.Call{Platform: "tui", Config: settings, Argument: argument})
			if err == nil || !strings.Contains(err.Error(), "/"+name+" was not run. "+unproven) {
				t.Errorf("/%s %s from a client icebath cannot verify = %q, %v, want it refused with the guard", name, argument, said, err)
			}
			said, err = run(tools.WithAuthor(context.Background(), tools.Author{ID: "user-a", Name: "User A"}),
				&slash.Call{Platform: "tui", Config: settings, Argument: argument})
			if err == nil || !strings.Contains(err.Error(), "requires interactive approval in a local icebath window") {
				t.Errorf("/%s %s sent in a chat sender's name = %q, %v, want it refused", name, argument, said, err)
			}
		}
	}
	if said, err := c.confirm(context.Background(), &slash.Call{Platform: "tui", Config: settings}); err != nil ||
		said != "No requests are waiting for confirmation." {
		t.Errorf("/confirm at an icebath window = %q, %v, want the empty list", said, err)
	}
	for name, run := range map[string]func(context.Context, *slash.Call) (string, error){"confirm": c.confirm, "refuse": c.refuse} {
		if said, err := run(context.Background(), &slash.Call{Platform: "tui", Config: settings, Argument: "abc123"}); err == nil ||
			!strings.Contains(err.Error(), "No pending request found for code ABC123") {
			t.Errorf("/%s abc123 at an icebath window = %q, %v, want the code looked up", name, said, err)
		}
	}
}
