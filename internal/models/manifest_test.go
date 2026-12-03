package models

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// A catalog the settings name by a reference is fetched from the address the variable names, and the log says the address as the settings
// write it, never the address it comes to
func TestTheCatalogAddressIsLoggedAsWritten(t *testing.T) {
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
	t.Setenv("ICEBATH_TEST_CATALOG", "http://"+at)
	// The online list is off until a person turns it on
	if err := cfg.Set(modelsconfig.CatalogEnabled, true); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(modelsconfig.CatalogProviders, map[string]any{"acme": map[string]any{"url": "${ICEBATH_TEST_CATALOG}/acme.json"}}); err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	was := log.Logger
	log.Logger = zerolog.New(&logged)
	t.Cleanup(func() { log.Logger = was })
	if block := m.override(cfg, "acme", false); block != nil {
		t.Fatalf("a catalog that does not answer gave %v", block)
	}
	if text := logged.String(); !strings.Contains(text, "${ICEBATH_TEST_CATALOG}/acme.json") || strings.Contains(text, at) {
		t.Fatalf("the log says %s", text)
	}
}
