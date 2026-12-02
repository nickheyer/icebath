package vault

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	vaultconfig "github.com/nickheyer/icebath/v2/internal/vault/config"
)

// A value written as a reference to a variable is kept as it is written once it was acted on, and any other value is left to what wrote it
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
		t.Fatalf("a value that names no variable was written again: %v", err)
	}
	if err := keepWritten(cfg, vaultconfig.KeyStorage, "${ICEBATH_TEST_STORAGE}"); err != nil {
		t.Fatal(err)
	}
	if cfg.Written(vaultconfig.KeyStorage) != "${ICEBATH_TEST_STORAGE}" || cfg.GetString(vaultconfig.KeyStorage) != "file" {
		t.Fatalf("the reference is kept as %v", cfg.Written(vaultconfig.KeyStorage))
	}
}
