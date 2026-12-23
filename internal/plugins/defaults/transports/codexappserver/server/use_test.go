package server

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	codexappserverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/codexappserver/v1"
)

// errWent marks a request that got past the check to the provider registry.
var errWent = errors.New("went on to the providers")

// fmtErr returns err's text, or "" for no error.
func fmtErr(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// TestTurningTheCodexAppOnNeedsCanLower verifies that CodexAppService.Use holds a request that hands a provider to the Codex app to
// CanLower before anything is written, while turning it off, back to icebath's own approvals, is not held.
func TestTurningTheCodexAppOnNeedsCanLower(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	// No provider registry is given, so a switch that gets past the check finds no provider, or panics on a use the registry does not
	// survive, either of which counts as going on.
	svc := &service{config: cfg}
	use := func(ctx context.Context, on bool) (err error) {
		defer func() {
			if recover() != nil {
				err = errWent
			}
		}()
		_, err = svc.Use(ctx, &codexappserverv1.UseRequest{Profile: "default", Provider: "vendor", On: on})
		return err
	}
	servertest.Ticketed(t, cfg)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		if err := use(ctx, true); connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "does not allow") {
			t.Errorf("CodexAppService.Use on through a ticket without CanLower = %v, want PermissionDenied", err)
		}
		// The profile has no such provider, so a switch that got past the check stops there.
		if err := use(ctx, false); !errors.Is(err, errWent) && !strings.Contains(fmtErr(err), "no provider named vendor") {
			t.Errorf("CodexAppService.Use off through a ticket without CanLower = %v, want it to go on", err)
		}
	})
}
