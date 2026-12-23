package server

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	pipelineconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	teamspipelinev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/teamspipeline/v1"
)

// errWent marks a request that got past the check to the pipeline.
var errWent = errors.New("went on to the pipeline")

// TestTurningSummariesOnNeedsCanLower verifies that TeamsPipelineService.Switch holds a request that turns meeting summaries on to CanLower
// before the switch is written, that Command keeps the refusal of /teams-pipeline on with its own code, and that turning summaries off
// is not held.
func TestTurningSummariesOnNeedsCanLower(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	pipelineconfig.Register(cfg)
	// No pipeline is given, so a switch that gets past the check panics on reporting its standing, which counts as going on.
	svc := &service{config: cfg}
	switched := func(ctx context.Context, on bool) (err error) {
		defer func() {
			if recover() != nil {
				err = errWent
			}
		}()
		_, err = svc.Switch(ctx, &teamspipelinev1.SwitchRequest{Profile: "default", On: on})
		return err
	}
	held := func(err error) bool {
		return connect.CodeOf(err) == connect.CodePermissionDenied && strings.HasPrefix(err.Error(), "permission_denied: This connection's")
	}
	servertest.Ticketed(t, cfg)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		if err := switched(ctx, true); !held(err) {
			t.Errorf("TeamsPipelineService.Switch on through a ticket without CanLower = %v, want PermissionDenied", err)
		}
		if _, err := svc.Command(ctx, &teamspipelinev1.CommandRequest{Profile: "default", Line: "on"}); !held(err) {
			t.Errorf("TeamsPipelineService.Command on through a ticket without CanLower = %v, want PermissionDenied", err)
		}
		if cfg.In("default").GetBool(pipelineconfig.Enabled) {
			t.Error("a refused request turned meeting summaries on")
		}
		if err := switched(ctx, false); !errors.Is(err, errWent) {
			t.Errorf("TeamsPipelineService.Switch off through a ticket without CanLower = %v, want it to go on", err)
		}
	})
}
