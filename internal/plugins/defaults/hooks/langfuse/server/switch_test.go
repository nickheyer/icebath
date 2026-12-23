package server

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	langfuseconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/langfuse/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/langfuse/traces"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	langfusev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/langfuse/v1"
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

// TestSwitchSaysWhatWouldLeaveAndThatTheSenderStopped verifies that while export is disabled the standing says what would be exported
// once it is enabled, rather than claiming an export, and carries no stopped-sender warning, and that once export is on with no running
// export service the standing says what is exported and warns that the sender is stopped.
func TestSwitchSaysWhatWouldLeaveAndThatTheSenderStopped(t *testing.T) {
	cfg := langfused(t)
	svc := &service{config: cfg, traces: traces.New(cfg, nil)}
	ctx := context.Background()
	off, err := svc.Switch(ctx, &langfusev1.SwitchRequest{Profile: "default"})
	if err != nil {
		t.Fatalf("Switch off error = %v", err)
	}
	disabled := off.GetStanding()
	if !strings.HasPrefix(disabled.GetLeaves(), "When enabled, ") || slices.Contains(disabled.GetWarnings(), traces.Stopped) ||
		disabled.GetHeadline() != "Off" {
		t.Fatalf("standing while disabled = %v, want what would leave once enabled and no stopped-sender warning", disabled)
	}
	profile := cfg.In("default")
	if err := profile.Set(langfuseconfig.PublicKey, "pk-lf-0123456789abcdef"); err != nil {
		t.Fatal(err)
	}
	if err := profile.Set(langfuseconfig.SecretKey, "sk-lf-fedcba9876543210"); err != nil {
		t.Fatal(err)
	}
	on, err := svc.Switch(ctx, &langfusev1.SwitchRequest{Profile: "default", On: true})
	if err != nil {
		t.Fatalf("Switch on error = %v", err)
	}
	exporting := on.GetStanding()
	if !exporting.GetOn() || !strings.HasPrefix(exporting.GetLeaves(), "Session prompts, replies, tool calls, and results for this profile "+
		"are exported to ") {
		t.Fatalf("standing while on = %v, want what is exported", exporting)
	}
	if !slices.Contains(exporting.GetWarnings(), traces.Stopped) || exporting.GetRunning() {
		t.Fatalf("standing while on with no export service = %v, want the stopped-sender warning", exporting)
	}
	if exporting.GetConfirm() == disabled.GetConfirm() || !strings.Contains(exporting.GetSaid(), traces.Stopped) {
		t.Fatalf("standing while on = %v, want the question to turn export off and the warning in the summary", exporting)
	}
}
