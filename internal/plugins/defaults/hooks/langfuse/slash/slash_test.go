package slash

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	langfuseconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// TestTurningTracingOnIsKeptToTheUser verifies that /langfuse on, which sends every turn off this computer, is refused to a sender who
// may not lower a protection (tools.GuardOf) before anything is written, and that /langfuse off stays open to that sender.
func TestTurningTracingOnIsKeptToTheUser(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	langfuseconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	c := commands{config: cfg}
	const unproven = "icebath cannot verify that you started this client."
	guarded := tools.WithGuard(context.Background(), unproven)
	profile := cfg.In("default")
	if said, err := c.run(guarded, &slash.Call{Argument: "on", Platform: "tui", Config: profile}); err == nil ||
		!strings.Contains(err.Error(), unproven) {
		t.Errorf("/langfuse on from a guarded sender = %q, %v, want it refused", said, err)
	}
	if profile.GetBool(langfuseconfig.Enabled) {
		t.Fatal("a refused /langfuse on turned tracing on")
	}
	if said, err := c.run(guarded, &slash.Call{Argument: "off", Platform: "tui", Config: profile}); err != nil {
		t.Errorf("/langfuse off from a guarded sender = %q, %v, want it allowed", said, err)
	}
}
