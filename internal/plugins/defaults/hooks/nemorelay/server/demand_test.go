package server

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	nemorelayconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	nemorelayv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/nemorelay/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/nemorelay/v1/nemorelayv1connect"
)

// TestWhatLetsAPluginRunNeedsCanLower verifies that NemoRelayService holds to CanLower, before anything runs or is written, turning the
// runtime on, saving the plugins file and letting a kept-out plugin run again, while keeping a plugin out is not held.
func TestWhatLetsAPluginRunNeedsCanLower(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	nemorelayconfig.Register(cfg)
	// No runtimes are given, so a request that gets past the check panics on its first use of them, which counts as going on.
	svc := &service{config: cfg}
	held := func(err error) bool {
		return connect.CodeOf(err) == connect.CodePermissionDenied && strings.Contains(err.Error(), "does not allow")
	}
	went := func(do func() error) (err error) {
		defer func() {
			if recover() != nil {
				err = nil
			}
		}()
		return do()
	}
	servertest.Ticketed(t, cfg)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		if err := svc.Switch(ctx, &nemorelayv1.SwitchRequest{Profile: "default", On: true},
			nemorelayv1connect.NemoRelayServiceSwitchServerStream{}); !held(err) {
			t.Errorf("NemoRelayService.Switch on through a ticket without CanLower = %v, want PermissionDenied", err)
		}
		if _, err := svc.Save(ctx, &nemorelayv1.SaveRequest{Profile: "default", Text: "plugins: []\n"}); !held(err) {
			t.Errorf("NemoRelayService.Save through a ticket without CanLower = %v, want PermissionDenied", err)
		}
		if _, err := svc.Keep(ctx, &nemorelayv1.KeepRequest{Profile: "default", Name: "redactor"}); !held(err) {
			t.Errorf("NemoRelayService.Keep letting a plugin run through a ticket without CanLower = %v, want PermissionDenied", err)
		}
		if err := went(func() error {
			_, err := svc.Keep(ctx, &nemorelayv1.KeepRequest{Profile: "default", Name: "redactor", Off: true})
			return err
		}); err != nil {
			t.Errorf("NemoRelayService.Keep keeping a plugin out through a ticket without CanLower = %v, want it allowed", err)
		}
	})
	if kept := cfg.In("default").GetStringSlice(nemorelayconfig.Off); !slices.Equal(kept, []string{"redactor"}) {
		t.Fatalf("kept-out plugins = %v, want only the one kept out", kept)
	}
}
