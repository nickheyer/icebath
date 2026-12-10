package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	onepasswordconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/onepassword/config"
	onepasswordsecrets "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/onepassword/secrets"
	"github.com/nickheyer/icebath/v2/internal/secrets"
	vaultconfig "github.com/nickheyer/icebath/v2/internal/vault/config"
)

// onepasswordOf creates a test service with the given config text and returns the service, config, and config file path.
func onepasswordOf(t *testing.T, text string) (*service, *config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	host := secrets.New(cfg)
	vaultconfig.Register(cfg)
	onepasswordconfig.Register(cfg)
	registry := &secrets.Registry{}
	store := onepasswordsecrets.Register(registry)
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
	if err := os.WriteFile(path, []byte(text+"other:\n  kept: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("other.kept", 1); err != nil {
		t.Fatal(err)
	}
	return &service{config: cfg, store: store}, cfg, path
}

func file(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// referenced is a sample config with variable references and a YAML comment.
const referenced = "secrets:\n  onepassword:\n    enabled: true\n    account: ${OP_TEST_ACCOUNT}\n" +
	"    service_account_token_env: ${OP_TEST_TOKEN_NAME}\n    # the program\n    binary_path: ${OP_TEST_PROGRAM}\n    env:\n" +
	"      API_KEY: op://${OP_TEST_VAULT}/OpenAI/credential\n"

func TestStateIsWritten(t *testing.T) {
	t.Setenv("OP_TEST_ACCOUNT", "my.1password.com")
	t.Setenv("OP_TEST_TOKEN_NAME", "OP_TEST_TOKEN")
	t.Setenv("OP_TEST_TOKEN", "ops_a-token-never-shown")
	t.Setenv("OP_TEST_PROGRAM", "/opt/op/op")
	t.Setenv("OP_TEST_VAULT", "Private")
	s, cfg, _ := onepasswordOf(t, referenced)
	state := s.settings(cfg, s.store.Host().Existing(cfg))
	if state.GetAccount() != "${OP_TEST_ACCOUNT}" || state.GetTokenEnv() != "${OP_TEST_TOKEN_NAME}" ||
		state.GetBinaryPath() != "${OP_TEST_PROGRAM}" {
		t.Fatalf("unexpected state: %v", state)
	}
	if refs := state.GetReferences(); len(refs) != 1 || refs[0].GetEnv() != "API_KEY" ||
		refs[0].GetReference() != "op://${OP_TEST_VAULT}/OpenAI/credential" {
		t.Fatalf("unexpected references: %v", refs)
	}
	// Look up the token in the expanded environment variable name.
	if !state.GetTokenSet() {
		t.Fatal("expected TokenSet to be true")
	}
	// Execution settings resolve all variable references.
	if pinned(cfg) != "/opt/op/op" || account(cfg) != "my.1password.com" {
		t.Fatalf("pinned = %q, account = %q", pinned(cfg), account(cfg))
	}
}

func TestSetupKeepsWhatIsWritten(t *testing.T) {
	t.Setenv("OP_TEST_TOKEN_NAME", "OP_TEST_TOKEN")
	_, cfg, path := onepasswordOf(t, referenced)
	before := file(t, path)
	// Passing back raw reference strings preserves the existing config file.
	if err := chosen(cfg, "${OP_TEST_ACCOUNT}", "${OP_TEST_TOKEN_NAME}", "${OP_TEST_PROGRAM}"); err != nil {
		t.Fatal(err)
	}
	if got := file(t, path); got != before {
		t.Fatalf("config file changed:\n%s", got)
	}
	// Signing in with a token clears only the account setting.
	if err := chosen(cfg, "", "", ""); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "    account: ${OP_TEST_ACCOUNT}\n", "", 1); got != want {
		t.Fatalf("got config:\n%s\nwant:\n%s", got, want)
	}
	// Invalid token variable names are rejected without modifying settings.
	if err := chosen(cfg, "", "not a name", ""); err == nil {
		t.Fatal("expected error for invalid token variable name")
	}
}
