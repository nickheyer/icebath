package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	monitoringconfig "github.com/lotekrelay/icebath/v2/internal/monitoring/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	monitoringv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/monitoring/v1"
)

// TestAMetricsTokenIsKeptFromAConnectionHeldToOneProfile verifies that a connection held to one profile is refused a /metrics token,
// which opens the metrics of every profile on the server, before one is made, while a client connected for every profile with the
// server's password is handed one.
func TestAMetricsTokenIsKeptFromAConnectionHeldToOneProfile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(monitoringconfig.TokenVariable, "")
	cfg := config.New(dir)
	svc := &service{config: cfg, monitoring: monitoring.New(cfg)}
	ticketed := servertest.Ticketed(t, cfg)
	// The server saves the token to the .env of the profile it runs, as it does once it starts.
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	ticketed("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		if _, err := svc.Token(ctx, &monitoringv1.TokenRequest{}); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("Token from a connection held to one profile = %v, want PermissionDenied", err)
		}
	})
	if made := cfg.Getenv(monitoringconfig.TokenVariable); made != "" {
		t.Fatalf("a refused Token request saved %s", monitoringconfig.TokenVariable)
	}
	answer, err := svc.Token(context.Background(), &monitoringv1.TokenRequest{})
	if err != nil {
		t.Fatalf("Token from a client connected for every profile = %v, want a token", err)
	}
	if answer.GetToken() == "" || answer.GetVariable() != monitoringconfig.TokenVariable {
		t.Errorf("Token = %+v, want a token in %s", answer, monitoringconfig.TokenVariable)
	}
}
