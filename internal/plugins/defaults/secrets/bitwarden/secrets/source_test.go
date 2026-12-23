package secrets

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	bitwardenconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/bitwarden/config"
	"github.com/lotekrelay/icebath/v2/internal/secrets"
	vaultconfig "github.com/lotekrelay/icebath/v2/internal/vault/config"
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
	// Token lookup expands ${VAR}, while user-facing Needs/Fetch messages preserve the unexpanded reference.
	if got := store.TokenEnv(cfg); got != "BW_TEST_UNSET_TOKEN" {
		t.Fatalf("TokenEnv = %s, want BW_TEST_UNSET_TOKEN", got)
	}
	fetch := secrets.Fetch{Config: cfg.Plain(), Env: map[string]string{}}
	short, sentence := store.Needs(context.Background(), fetch)
	if short != "Needs an access token" || !strings.Contains(sentence, "${BW_TEST_TOKEN_NAME}") ||
		strings.Contains(sentence, "BW_TEST_UNSET_TOKEN") {
		t.Fatalf("Needs = %q: %q", short, sentence)
	}
	result := store.Fetch(context.Background(), fetch)
	if !strings.Contains(result.Error, "${BW_TEST_TOKEN_NAME}") || strings.Contains(result.Error, "BW_TEST_UNSET_TOKEN") {
		t.Fatalf("Fetch error = %q", result.Error)
	}
}

// TestBwsReadsTheServerOfTheKeysFile verifies that bws gets the server the store sets, keeps the BWS_SERVER_URL of the environment when
// the store sets none, and always gets the token in the variable bws reads.
func TestBwsReadsTheServerOfTheKeysFile(t *testing.T) {
	env := map[string]string{bitwardenconfig.ServerURLEnv: EUServer}
	if got := child(env, "0.token", "")[bitwardenconfig.ServerURLEnv]; got != EUServer {
		t.Fatalf("child(no server)[%s] = %q, want the environment's %s", bitwardenconfig.ServerURLEnv, got, EUServer)
	}
	if got := child(env, "0.token", "https://bw.example.com")[bitwardenconfig.ServerURLEnv]; got != "https://bw.example.com" {
		t.Fatalf("child(server)[%s] = %q, want the store's server", bitwardenconfig.ServerURLEnv, got)
	}
	if got := child(nil, "0.token", "")[accessTokenEnv]; got != "0.token" {
		t.Fatalf("child()[%s] = %q, want the token", accessTokenEnv, got)
	}
	if env[accessTokenEnv] != "" {
		t.Fatal("child() wrote the token into the environment it was given")
	}
}

// TestDescribeSaysTheServerAndSettingsAsWritten verifies that the facts /secrets status and SecretService.Sources give for Bitwarden say
// a setting written as a ${NAME} reference as written, and the server bws uses with where it comes from.
func TestDescribeSaysTheServerAndSettingsAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("BW_TEST_PROJECT", "project-one")
	t.Setenv("BW_TEST_OFFLINE", "true")
	cfg := config.New(dir)
	host := secrets.New(cfg)
	pk := packages.New(cfg)
	vaultconfig.Register(cfg)
	bitwardenconfig.Register(cfg)
	registry := &secrets.Registry{}
	store := Register(registry, &pk.Registry)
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
	text := "secrets:\n  bitwarden:\n    project_id: ${BW_TEST_PROJECT}\n    encrypted_cache:\n      enabled: ${BW_TEST_OFFLINE}\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("other.kept", 1); err != nil {
		t.Fatal(err)
	}
	said := map[string]string{}
	for _, fact := range store.Describe(context.Background(), secrets.Fetch{Config: cfg.Plain(),
		Env: map[string]string{bitwardenconfig.ServerURLEnv: EUServer}}) {
		said[fact.Label] = fact.Value
	}
	for label, want := range map[string]string{"Project": "${BW_TEST_PROJECT}", "Server": EUServer + " from " + bitwardenconfig.ServerURLEnv,
		"Region": "EU cloud", "Offline copy": "${BW_TEST_OFFLINE}", "Override existing": "On"} {
		if said[label] != want {
			t.Fatalf("fact %s = %q, want %q (all: %v)", label, said[label], want, said)
		}
	}
	if said["Program"] == "" {
		t.Fatalf("Describe() says no program: %v", said)
	}
}
