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

// The 1Password service of a profile whose settings file holds the text, written once as icebath writes it so a write after it changes
// only what it writes. The service, the settings and the path of the file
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

// 1Password with its account, the variable of its token, its program and a reference each named by reference, and a comment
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
		t.Fatalf("the state says %v", state)
	}
	if refs := state.GetReferences(); len(refs) != 1 || refs[0].GetEnv() != "API_KEY" ||
		refs[0].GetReference() != "op://${OP_TEST_VAULT}/OpenAI/credential" {
		t.Fatalf("the references are said as %v", refs)
	}
	// The token is looked for in the variable the setting reads as
	if !state.GetTokenSet() {
		t.Fatal("the token the setting names is not found")
	}
	// What op runs with reads every reference
	if pinned(cfg) != "/opt/op/op" || account(cfg) != "my.1password.com" {
		t.Fatalf("op runs as %q for %q", pinned(cfg), account(cfg))
	}
}

func TestSetupKeepsWhatIsWritten(t *testing.T) {
	t.Setenv("OP_TEST_TOKEN_NAME", "OP_TEST_TOKEN")
	_, cfg, path := onepasswordOf(t, referenced)
	before := file(t, path)
	// The account, the variable of the token and the program sent back as the state says them leave the file as it is
	if err := chosen(cfg, "${OP_TEST_ACCOUNT}", "${OP_TEST_TOKEN_NAME}", "${OP_TEST_PROGRAM}"); err != nil {
		t.Fatal(err)
	}
	if got := file(t, path); got != before {
		t.Fatalf("set up again as written, the file reads\n%s", got)
	}
	// Signing in with a token takes the account out, and nothing else
	if err := chosen(cfg, "", "", ""); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "    account: ${OP_TEST_ACCOUNT}\n", "", 1); got != want {
		t.Fatalf("set up with a token, the file reads\n%s\nrather than\n%s", got, want)
	}
	// A variable no token can be kept in is refused, the settings as they were
	if err := chosen(cfg, "", "not a name", ""); err == nil {
		t.Fatal("a variable no token can be kept in was saved")
	}
}
