package slash

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	nemorelayconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// TestWhatLetsAPluginRunIsKeptToTheUser verifies that /nemorelay on, run and reinstall, which let third-party plugins run, are refused to a
// sender who may not lower a protection (tools.GuardOf) before anything runs or is written, and that keeping a plugin out stays open to
// that sender.
func TestWhatLetsAPluginRunIsKeptToTheUser(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	nemorelayconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	// No runtimes are given, so a command that gets past the check to the runtime panics and fails the test.
	c := commands{config: cfg}
	const unproven = "icebath cannot verify that you started this client."
	guarded := tools.WithGuard(context.Background(), unproven)
	profile := cfg.In("default")
	for _, line := range []string{"on", "run redactor", "reinstall"} {
		if said, err := c.run(guarded, &slash.Call{Argument: line, Platform: "tui", Config: profile}); err == nil ||
			!strings.Contains(err.Error(), unproven) {
			t.Errorf("/nemorelay %s from a guarded sender = %q, %v, want it refused", line, said, err)
		}
	}
	if said, err := c.run(guarded, &slash.Call{Argument: "keep redactor", Platform: "tui", Config: profile}); err != nil {
		t.Errorf("/nemorelay keep from a guarded sender = %q, %v, want it allowed", said, err)
	}
	if kept := profile.GetStringSlice(nemorelayconfig.Off); !slices.Equal(kept, []string{"redactor"}) {
		t.Fatalf("kept-out plugins = %v, want only the one kept out", kept)
	}
}
