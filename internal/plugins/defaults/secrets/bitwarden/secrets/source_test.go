package secrets

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	bitwardenconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/bitwarden/config"
	"github.com/nickheyer/icebath/v2/internal/secrets"
	vaultconfig "github.com/nickheyer/icebath/v2/internal/vault/config"
)

func TestTokenIsNamedAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("BW_TEST_TOKEN_NAME", "BW_TEST_UNSET_TOKEN")
	cfg := config.New(dir)
	host := secrets.New(cfg)
	vaultconfig.Register(cfg)
	bitwardenconfig.Register(cfg)
	registry := &secrets.Registry{}
	store := Register(registry, nil)
	host.Register(registry)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg.ProfileDir("default"), "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	text := "secrets:\n  bitwarden:\n    enabled: true\n    project_id: project-one\n    access_token_env: ${BW_TEST_TOKEN_NAME}\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("other.kept", 1); err != nil {
		t.Fatal(err)
	}
	// The token is looked for in the variable the setting reads as, and a person is told of the variable as the setting is written
	if got := store.TokenEnv(cfg); got != "BW_TEST_UNSET_TOKEN" {
		t.Fatalf("the token is read from %s", got)
	}
	fetch := secrets.Fetch{Config: cfg.Plain(), Env: map[string]string{}}
	short, sentence := store.Needs(context.Background(), fetch)
	if short != "Needs an access token" || !strings.Contains(sentence, "${BW_TEST_TOKEN_NAME}") ||
		strings.Contains(sentence, "BW_TEST_UNSET_TOKEN") {
		t.Fatalf("Bitwarden says it needs %q: %q", short, sentence)
	}
	result := store.Fetch(context.Background(), fetch)
	if !strings.Contains(result.Error, "${BW_TEST_TOKEN_NAME}") || strings.Contains(result.Error, "BW_TEST_UNSET_TOKEN") {
		t.Fatalf("the fetch failed with %q", result.Error)
	}
}
