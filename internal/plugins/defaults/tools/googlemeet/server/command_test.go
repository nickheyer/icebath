package server

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	googlemeetv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/googlemeet/v1"
)

// TestCommandKeepsTheStandingRefusalsCode verifies that /meet signin run through MeetService.Command by a client without CanLower is
// refused with PermissionDenied and its own words, as MeetService.SignIn's guard refuses it, not as a failed precondition.
func TestCommandKeepsTheStandingRefusalsCode(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	// No meeting bot is given, so a sign-in that gets past the check panics and fails the test.
	svc := &service{config: cfg}
	servertest.Ticketed(t, cfg)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		said, err := svc.Command(ctx, &googlemeetv1.CommandRequest{Profile: "default", Line: "signin"})
		if connect.CodeOf(err) != connect.CodePermissionDenied || !strings.HasPrefix(err.Error(), "permission_denied: This connection's") {
			t.Errorf("MeetService.Command signin through a ticket without CanLower = %v, %v, want PermissionDenied", said, err)
		}
	})
}
