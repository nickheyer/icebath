package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	spotifyv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/spotify/v1"
)

// TestSigningInIsKeptToTheUser verifies that /spotify signin, which saves the account's tokens for the agent, is refused to a sender who
// may not lower a protection (tools.GuardOf) and held to CanLower for a client (server.Demand) before a sign-in starts or a pasted address
// is delivered, and that SpotifyService.Command keeps the refusal's own code, as SpotifyService.SignIn's guard refuses it.
func TestSigningInIsKeptToTheUser(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	// No accounts are given, so a sign-in that gets past the checks panics and fails the test.
	v := &Verbs{config: cfg}
	from := From{Profile: "default"}
	const unproven = "icebath cannot verify that you started this client."
	guarded := tools.WithGuard(context.Background(), unproven)
	for _, line := range []string{"signin", "signin http://127.0.0.1:8888/callback?code=abc"} {
		if said, err := v.Run(guarded, from, line); err == nil || !strings.Contains(err.Error(), unproven) {
			t.Errorf("/spotify %s from a guarded sender = %q, %v, want it refused", line, said, err)
		}
	}
	servertest.Ticketed(t, cfg)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		if said, err := v.Run(ctx, from, "signin"); connect.CodeOf(err) != connect.CodePermissionDenied ||
			!strings.Contains(err.Error(), "does not allow") {
			t.Errorf("/spotify signin through a ticket without CanLower = %q, %v, want PermissionDenied", said, err)
		}
		said, err := (&service{config: cfg, verbs: v}).Command(ctx, &spotifyv1.CommandRequest{Profile: "default", Line: "signin"})
		if connect.CodeOf(err) != connect.CodePermissionDenied || !strings.HasPrefix(err.Error(), "permission_denied: This connection's") {
			t.Errorf("SpotifyService.Command signin through a ticket without CanLower = %v, %v, want PermissionDenied", said, err)
		}
	})
}
