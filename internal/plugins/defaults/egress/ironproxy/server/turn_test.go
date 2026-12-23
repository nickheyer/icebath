package server

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	ironconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/egress/ironproxy/config"
)

// TestSetupKeepsReferences verifies that variable references matching the target value are preserved while new values are flagged for overwrite.
func TestSetupKeepsReferences(t *testing.T) {
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: ironconfig.Key, Title: "Key proxy", Settings: []config.Setting{
		{Key: ironconfig.TunnelPort, Title: "Port", Default: ironconfig.DefaultTunnelPort},
		{Key: ironconfig.Source, Title: "Source", Default: ironconfig.FromEnv},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	t.Setenv("ICEBATH_TEST_PORT", "9191")
	t.Setenv("ICEBATH_TEST_SOURCE", ironconfig.FromBitwarden)
	if err := cfg.Set(ironconfig.TunnelPort, "${ICEBATH_TEST_PORT}"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(ironconfig.Source, "${ICEBATH_TEST_SOURCE}"); err != nil {
		t.Fatal(err)
	}
	if !kept(cfg, ironconfig.TunnelPort, 9191) || !kept(cfg, ironconfig.Source, ironconfig.FromBitwarden) {
		t.Fatal("variable reference matching target value was not preserved")
	}
	if kept(cfg, ironconfig.TunnelPort, 9292) || kept(cfg, ironconfig.Source, ironconfig.FromEnv) {
		t.Fatal("new value was unexpectedly preserved")
	}
	// Verify credentialSource returns the raw written reference.
	if got := credentialSource(cfg); got != "${ICEBATH_TEST_SOURCE}" {
		t.Fatalf("credentialSource(cfg) = %q, want ${ICEBATH_TEST_SOURCE}", got)
	}
}
