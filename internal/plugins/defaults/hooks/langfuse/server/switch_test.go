package server

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	langfuseconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/server/servertest"
	langfusev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/langfuse/v1"
)

// TestTurningTracingOnNeedsCanLower verifies that LangfuseService.Switch holds a request that turns tracing on to CanLower before it
// writes anything, while turning tracing off is not held.
func TestTurningTracingOnNeedsCanLower(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	langfuseconfig.Register(cfg)
	// No traces are given, so a switch that gets past the check panics on reporting its standing, which counts as going on.
	svc := &service{config: cfg}
	switched := func(ctx context.Context, on bool) (err error) {
		defer func() {
			if recover() != nil {
				err = nil
			}
		}()
		_, err = svc.Switch(ctx, &langfusev1.SwitchRequest{Profile: "default", On: on})
		return err
	}
	servertest.Ticketed(t, cfg)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		if err := switched(ctx, true); connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "does not allow") {
			t.Errorf("LangfuseService.Switch on through a ticket without CanLower = %v, want PermissionDenied", err)
		}
		if err := switched(ctx, false); err != nil {
			t.Errorf("LangfuseService.Switch off through a ticket without CanLower = %v, want it allowed", err)
		}
	})
	if cfg.In("default").GetBool(langfuseconfig.Enabled) {
		t.Fatal("a refused LangfuseService.Switch turned tracing on")
	}
}
