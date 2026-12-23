package models

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// TestTheEndpointIsLoggedAsWritten verifies that context-window warnings log the unexpanded configured address rather than the resolved endpoint.
func TestTheEndpointIsLoggedAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	m := New(cfg, new(provider.Registry))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	gone, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	at := gone.Addr().String()
	gone.Close()
	base := "http://" + at + "/v1"
	route := provider.Route{Provider: "own", Model: "vendor/model-a", BaseURL: base,
		Address: provider.Written{As: "http://${ICEBATH_TEST_ENDPOINT}/v1", Read: base}}
	var logged bytes.Buffer
	was := log.Logger
	log.Logger = zerolog.New(&logged)
	t.Cleanup(func() { log.Logger = was })
	if n := m.ContextLength(context.Background(), cfg, route); n != DefaultContext {
		t.Fatalf("ContextLength = %d for unknown model on unreachable endpoint, want %d", n, DefaultContext)
	}
	if text := logged.String(); !strings.Contains(text, "http://${ICEBATH_TEST_ENDPOINT}/v1") || strings.Contains(text, at) {
		t.Fatalf("unexpected log output: %s", text)
	}
}
