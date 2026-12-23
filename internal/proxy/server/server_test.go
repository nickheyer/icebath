package server

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	proxyconfig "github.com/lotekrelay/icebath/v2/internal/proxy/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	proxyv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/proxy/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/proxy/v1/proxyv1connect"
)

// TestSharingTheSignInIsGuarded verifies that turning the sign-in proxy on and choosing its upstream need the capability writing its
// settings needs, and that reading it and turning it off do not.
func TestSharingTheSignInIsGuarded(t *testing.T) {
	want := map[string]string{
		proxyv1connect.SignInProxyServiceStartProcedure:  server.CanLower,
		proxyv1connect.SignInProxyServiceChooseProcedure: server.CanLower,
	}
	if got := (&service{}).Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
}

// TestStartingNeedsTheTermsConfirmed verifies that SignInProxyService.Start refuses to turn the proxy on before the user confirmed the
// provider terms, and leaves it off.
func TestStartingNeedsTheTermsConfirmed(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	proxyconfig.Register(cfg, func() []config.Option { return nil })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	// Start resolves the profile before it reads whether the proxy is on, so the profile has to exist, as it does on a real server.
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	s := &service{config: cfg}
	_, err := s.Start(context.Background(), &proxyv1.StartRequest{Profile: "default"})
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), proxyconfig.Notice) {
		t.Fatalf("Start(not consented) = %v, want the terms to confirm", err)
	}
	if cfg.In("default").GetBool(proxyconfig.Enabled) {
		t.Fatal("a refused Start turned the sign-in proxy on")
	}
	if got := BaseURL("127.0.0.1:8653"); got != "http://127.0.0.1:8653/v1" {
		t.Errorf("BaseURL() = %q", got)
	}
}
