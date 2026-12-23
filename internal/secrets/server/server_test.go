package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/secrets"
	secretsconfig "github.com/lotekrelay/icebath/v2/internal/secrets/config"
	secretsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/secrets/v1"
)

// keeper is a test mapped store using keeper:// references.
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
	// Write config through cfg.Set so subsequent reads parse the updated file.
	if err := cfg.Set("other.kept", 1); err != nil {
		t.Fatal(err)
	}
	s := &service{verbs: &Verbs{config: cfg, secrets: host}}
	listed, err := s.Sources(context.Background(), &secretsv1.SourcesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.GetSources()) != 1 {
		t.Fatalf("got sources %v, want 1", listed.GetSources())
	}
	source := listed.GetSources()[0]
	// Preserve unexpanded ${NAME} syntax in TokenEnv and Bindings.
	if source.GetTokenEnv() != "${KEEPER_TOKEN_NAME}" {
		t.Fatalf("got TokenEnv %q, want ${KEEPER_TOKEN_NAME}", source.GetTokenEnv())
	}
	if bindings := source.GetBindings(); len(bindings) != 1 || bindings[0].GetVariable() != "API_KEY" ||
		bindings[0].GetReference() != "keeper://${KEEPER_VAULT}/api" {
		t.Fatalf("got Bindings %v", bindings)
	}
	if source.GetFills() != 1 {
		t.Fatalf("got Fills %d, want 1", source.GetFills())
	}
}

// keeping builds SecretService over a settings folder of its own with the keeper store and the profile settings in text.
func keeping(t *testing.T, text string) (*service, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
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
	if err := os.WriteFile(path, []byte(text+"other:\n  kept: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("other.kept", 1); err != nil {
		t.Fatal(err)
	}
	return &service{verbs: &Verbs{config: cfg, secrets: host}}, cfg
}

// TestVariablesAreAddedRenamedAndRemovedOverTheService verifies that Bind with add refuses a variable the store maps, that Rename keeps
// the reference as written, that Unbind of a variable the store does not map is CodeNotFound, and that a preview carries typed actions
// with their words.
func TestVariablesAreAddedRenamedAndRemovedOverTheService(t *testing.T) {
	t.Setenv("KEEPER_VAULT", "prod")
	s, cfg := keeping(t, "secrets:\n  keeper:\n    env:\n      API_KEY: keeper://${KEEPER_VAULT}/api\n")
	ctx := context.Background()
	if _, err := s.Bind(ctx, &secretsv1.BindRequest{Name: "keeper", Variable: "API_KEY", Reference: "keeper://vault/other", Add: true}); connect.CodeOf(err) !=
		connect.CodeFailedPrecondition {
		t.Fatalf("Bind(add, mapped) = %v, want a refusal", err)
	}
	added, err := s.Bind(ctx, &secretsv1.BindRequest{Name: "keeper", Variable: "NEW_KEY", Reference: "keeper://vault/new", Add: true})
	if err != nil || !strings.Contains(added.GetNote(), "once it is on") {
		t.Fatalf("Bind(add, new) = %v, %v; want a note that the store is off", added, err)
	}
	if _, err := s.Rename(ctx, &secretsv1.RenameRequest{Name: "keeper", Variable: "API_KEY", To: "NEW_KEY"}); connect.CodeOf(err) !=
		connect.CodeFailedPrecondition {
		t.Fatalf("Rename onto a mapped variable = %v, want a refusal", err)
	}
	renamed, err := s.Rename(ctx, &secretsv1.RenameRequest{Name: "keeper", Variable: "API_KEY", To: "OPENAI_API_KEY"})
	if err != nil || renamed.GetNote() != "Keeper fills OPENAI_API_KEY instead of API_KEY." {
		t.Fatalf("Rename = %v, %v", renamed, err)
	}
	listed, err := s.Sources(ctx, &secretsv1.SourcesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var references []string
	for _, binding := range listed.GetSources()[0].GetBindings() {
		references = append(references, binding.GetVariable()+"="+binding.GetReference())
	}
	if strings.Join(references, " ") != "NEW_KEY=keeper://vault/new OPENAI_API_KEY=keeper://${KEEPER_VAULT}/api" {
		t.Fatalf("bindings = %v", references)
	}
	if _, err := s.Unbind(ctx, &secretsv1.UnbindRequest{Name: "keeper", Variable: "API_KEY"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("Unbind of a variable the store does not map = %v, want CodeNotFound", err)
	}
	previewed, err := s.Preview(ctx, &secretsv1.PreviewRequest{Name: "keeper"})
	if err != nil {
		t.Fatal(err)
	}
	for _, outcome := range previewed.GetOutcomes() {
		if outcome.GetAction() != secretsv1.Action_ACTION_UNRESOLVED || outcome.GetSaid() != "Not found in the store" {
			t.Fatalf("outcome %v, want unresolved with its words", outcome)
		}
	}
	if len(previewed.GetOutcomes()) != 2 {
		t.Fatalf("outcomes = %v, want both mapped variables unresolved", previewed.GetOutcomes())
	}
	if _, err := s.Switch(ctx, &secretsv1.SwitchRequest{Name: "nothing", On: true}); connect.CodeOf(err) != connect.CodeFailedPrecondition ||
		!strings.Contains(err.Error(), "keeper") {
		t.Fatalf("Switch(unknown) = %v, want a refusal naming the stores", err)
	}
	switched, err := s.Switch(ctx, &secretsv1.SwitchRequest{Name: "keeper", On: true})
	if err != nil || !strings.HasPrefix(switched.GetNote(), "Keeper is on") {
		t.Fatalf("Switch(on) = %v, %v", switched, err)
	}
	if !cfg.GetBool(secretsconfig.Of("keeper", secretsconfig.Enabled)) {
		t.Fatal("Switch(on) left the store off")
	}
}
