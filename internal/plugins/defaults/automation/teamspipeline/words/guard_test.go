package words

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	pipelineconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// TestTurningSummariesOnIsKeptToTheUser verifies that /teams-pipeline on, which sends every Teams transcript to the summary model, is
// refused to a guarded sender and to a client run through TeamsPipelineService.Command without CanLower, leaving summaries off, while
// turning them off stays open.
func TestTurningSummariesOnIsKeptToTheUser(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	pipelineconfig.Register(cfg)
	const unproven = "icebath cannot verify that you started this client."
	guarded := tools.WithGuard(context.Background(), unproven)
	if said, err := Run(guarded, nil, cfg, "on", "tui"); err == nil || !strings.Contains(err.Error(), unproven) {
		t.Errorf("/teams-pipeline on from a guarded sender = %q, %v, want it refused", said, err)
	}
	if cfg.GetBool(pipelineconfig.Enabled) {
		t.Fatal("a refused /teams-pipeline on turned summaries on")
	}
	servertest.Ticketed(t, cfg)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		if said, err := Run(ctx, nil, cfg, "on", "tui"); err == nil || !strings.Contains(err.Error(), "does not allow") {
			t.Errorf("/teams-pipeline on through a ticket without CanLower = %q, %v, want it refused", said, err)
		}
	})
	if said, err := Run(guarded, nil, cfg.In("default"), "off", "tui"); err != nil {
		t.Errorf("/teams-pipeline off from a guarded sender = %q, %v, want it allowed", said, err)
	}
}
