package server

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	ironconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/config"
)

// A setting the setup would write the value it holds already is left as it is written when it names a variable, so the reference is never
// written over by the value it stands for. Any other value is written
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
		t.Fatal("a reference that comes to the value is written over")
	}
	if kept(cfg, ironconfig.TunnelPort, 9292) || kept(cfg, ironconfig.Source, ironconfig.FromEnv) {
		t.Fatal("a new value is left unwritten")
	}
	// Where the credentials come from is told as the settings write it
	if got := credentialSource(cfg); got != "${ICEBATH_TEST_SOURCE}" {
		t.Fatalf("the source is told as %q", got)
	}
}
