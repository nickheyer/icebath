package vault

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	vaultconfig "github.com/lotekrelay/icebath/v2/internal/vault/config"
)

// TestReferencesAreKeptAsWritten verifies that env-var references are preserved in config while literal values are left untouched.
func TestReferencesAreKeptAsWritten(t *testing.T) {
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: vaultconfig.Key, Title: "Vault", Settings: []config.Setting{
		{Key: vaultconfig.KeyStorage, Title: "Key", Default: "file"},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	t.Setenv("ICEBATH_TEST_STORAGE", "file")
	if err := cfg.Set(vaultconfig.KeyStorage, "file"); err != nil {
		t.Fatal(err)
	}
	if err := keepWritten(cfg, vaultconfig.KeyStorage, "keyring"); err != nil || cfg.Written(vaultconfig.KeyStorage) != "file" {
		t.Fatalf("keepWritten overwrote non-reference value: %v", err)
	}
	if err := keepWritten(cfg, vaultconfig.KeyStorage, "${ICEBATH_TEST_STORAGE}"); err != nil {
		t.Fatal(err)
	}
	if cfg.Written(vaultconfig.KeyStorage) != "${ICEBATH_TEST_STORAGE}" || cfg.GetString(vaultconfig.KeyStorage) != "file" {
		t.Fatalf("Written(KeyStorage) = %v, want ${ICEBATH_TEST_STORAGE}", cfg.Written(vaultconfig.KeyStorage))
	}
}
