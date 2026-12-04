package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/secrets"
	secretsconfig "github.com/nickheyer/icebath/v2/internal/secrets/config"
	secretsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/secrets/v1"
)

// A store that fills named variables from keeper:// references, with a credential whose variable its section names. It is never fetched
type keeper struct{}

func (keeper) Spec() secrets.Spec {
	return secrets.Spec{Name: "keeper", Label: "Keeper", Short: "Keeper", Shape: secrets.Mapped, Scheme: "keeper",
		Example: "keeper://vault/key", TokenSetting: "token_env", TokenEnv: "KEEPER_TOKEN"}
}

func (keeper) Fetch(context.Context, secrets.Fetch) secrets.Result {
	return secrets.Result{Secrets: map[string]string{}}
}

func TestSourcesAreSaidAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("KEEPER_VAULT", "prod")
	t.Setenv("KEEPER_TOKEN_NAME", "REAL_TOKEN")
	cfg := config.New(dir)
	host := secrets.New(cfg)
	cfg.Register(config.Sections{{Key: secretsconfig.Section("keeper"), Parent: secretsconfig.Key, Title: "Keeper",
		Settings: []config.Setting{
			{Key: secretsconfig.Of("keeper", secretsconfig.Enabled), Title: "Load", Default: false},
			{Key: secretsconfig.Of("keeper", "token_env"), Title: "Token", Default: "KEEPER_TOKEN"},
			{Key: secretsconfig.Of("keeper", secretsconfig.Env), Title: "Variables", Default: map[string]any{},
				Entry: &config.Entry{Noun: "variable", Fields: []config.Setting{{Title: "Reference", Default: ""}}}},
		}}})
	host.Register(secrets.Sources{keeper{}})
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
	text := "secrets:\n  keeper:\n    enabled: true\n    token_env: ${KEEPER_TOKEN_NAME}\n    env:\n" +
		"      API_KEY: keeper://${KEEPER_VAULT}/api\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	// Written once as icebath writes it, so the settings read the file as it now is
	if err := cfg.Set("other.kept", 1); err != nil {
		t.Fatal(err)
	}
	s := &service{config: cfg, secrets: host}
	listed, err := s.Sources(context.Background(), &secretsv1.SourcesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.GetSources()) != 1 {
		t.Fatalf("the stores are listed as %v", listed.GetSources())
	}
	source := listed.GetSources()[0]
	// The variable of the credential and every reference are said as they are written, never as the variables they name
	if source.GetTokenEnv() != "${KEEPER_TOKEN_NAME}" {
		t.Fatalf("the variable of the credential is said as %s", source.GetTokenEnv())
	}
	if bindings := source.GetBindings(); len(bindings) != 1 || bindings[0].GetVariable() != "API_KEY" ||
		bindings[0].GetReference() != "keeper://${KEEPER_VAULT}/api" {
		t.Fatalf("the bindings are said as %v", bindings)
	}
	if source.GetFills() != 1 {
		t.Fatalf("the store fills %d variables", source.GetFills())
	}
}
