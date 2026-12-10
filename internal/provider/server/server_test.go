package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/models"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
)

type kinds struct{}

func (kinds) Specs() []provider.Spec {
	return []provider.Spec{{Name: "acme", DisplayName: "Acme", BaseURL: "https://acme.test/v1", Mode: provider.ModeChatCompletions,
		Auth: provider.AuthAPIKey}}
}

// serving creates a test ProviderService, config, and config.yaml path with guards registered.
func serving(t *testing.T) (*service, *config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	p := provider.New(cfg)
	p.Register(kinds{})
	keys := credentials.New()
	keys.Register(credentials.Keyed{Provider: "acme", Variables: []string{"ICEBATH_TEST_ACME_KEY"}})
	s := &service{config: cfg, providers: p, transports: transport.New(cfg), credentials: keys, models: models.New(cfg, &p.Registry)}
	s.guard()
	t.Cleanup(func() { _ = s.Close() })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return s, cfg, filepath.Join(cfg.ProfileDir("default"), "config.yaml")
}

// filed writes text to config.yaml and triggers a config write so formatting matches icebath output.
func filed(t *testing.T, cfg *config.Config, path, text string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text+"other:\n  kept: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("other.kept", 1); err != nil {
		t.Fatal(err)
	}
	return reread(t, path)
}

func reread(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// replaced applies exact single-occurrence string replacements to text.
func replaced(t *testing.T, text string, pairs ...string) string {
	t.Helper()
	for i := 0; i+1 < len(pairs); i += 2 {
		if n := strings.Count(text, pairs[i]); n != 1 {
			t.Fatalf("expected 1 occurrence of %q, found %d:\n%s", pairs[i], n, text)
		}
		text = strings.Replace(text, pairs[i], pairs[i+1], 1)
	}
	return text
}

// Provider configuration using environment variable references.
const written = `providers:
  acme:
    type: acme
    title: ${ACME_TEAM} models
    base_url: https://${ACME_HOST}/v1
    default_model: ${ACME_MODEL}
    models:
      - a1
      - ${ACME_MODEL}
    on_exhausted: ${ACME_EXHAUSTED}
    ignored:
      - ${ACME_SOURCE}
    accounts:
      work:
        title: ${ACME_TEAM} work
        key_env: ${ACME_SOURCE}
models:
  overrides:
    acme:
      _default:
        supports_tools: true
`

// Environment variable values that must remain unexpanded in RPC responses.
func referenced(t *testing.T) {
	t.Setenv("ACME_HOST", "acme.example")
	t.Setenv("ACME_TEAM", "Platform")
	t.Setenv("ACME_MODEL", "a2")
	t.Setenv("ACME_EXHAUSTED", "rotate")
	t.Setenv("ACME_SOURCE", "ACME_SECRET_SOURCE")
}

func TestListedAsWritten(t *testing.T) {
	s, cfg, path := serving(t)
	referenced(t)
	ctx := context.Background()
	filed(t, cfg, path, written)
	listed, err := s.List(ctx, &providerv1.ListRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.GetProviders()) != 1 {
		t.Fatalf("listed %v", listed.GetProviders())
	}
	entry := listed.GetProviders()[0]
	switch {
	case entry.GetDisplayName() != "${ACME_TEAM} models":
		t.Fatalf("DisplayName = %q", entry.GetDisplayName())
	case entry.GetBaseUrl() != "https://${ACME_HOST}/v1":
		t.Fatalf("BaseUrl = %q", entry.GetBaseUrl())
	case entry.GetDefaultModel() != "${ACME_MODEL}":
		t.Fatalf("DefaultModel = %q", entry.GetDefaultModel())
	case !slices.Equal(entry.GetModels(), []string{"a1", "${ACME_MODEL}"}):
		t.Fatalf("Models = %v", entry.GetModels())
	case entry.GetOnExhausted() != "${ACME_EXHAUSTED}":
		t.Fatalf("OnExhausted = %q", entry.GetOnExhausted())
	case !slices.Equal(entry.GetIgnored(), []string{"${ACME_SOURCE}"}):
		t.Fatalf("Ignored = %v", entry.GetIgnored())
	case len(entry.GetAccounts()) != 1 || entry.GetAccounts()[0].GetTitle() != "${ACME_TEAM} work" || entry.GetAccounts()[0].GetKeyEnv() != "${ACME_SOURCE}":
		t.Fatalf("Accounts = %v", entry.GetAccounts())
	}
	// Expanded variable values must not appear anywhere in the List response.
	text, err := protojson.Marshal(listed)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"acme.example", "Platform", "ACME_SECRET_SOURCE"} {
		if strings.Contains(string(text), value) {
			t.Fatalf("listing leaked expanded value %q:\n%s", value, text)
		}
	}
	// Expanded values must not appear in Limits either.
	limits, err := s.Limits(ctx, &providerv1.LimitsRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if len(limits.GetLimits()) != 1 || !limits.GetLimits()[0].GetTools() || limits.GetLimits()[0].GetProviderTitle() != "${ACME_TEAM} models" {
		t.Fatalf("limits = %v", limits.GetLimits())
	}
}

func TestSavedBackAsWritten(t *testing.T) {
	s, cfg, path := serving(t)
	referenced(t)
	ctx := context.Background()
	before := filed(t, cfg, path, written)
	listed, err := s.List(ctx, &providerv1.ListRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	entry := listed.GetProviders()[0]
	// Saving back the shown base URL must leave config.yaml unchanged.
	if err := cfg.Change(entry.GetSection()+".base_url", entry.GetBaseUrl()); err != nil {
		t.Fatal(err)
	}
	if got := reread(t, path); got != before {
		t.Fatalf("saving shown base_url modified config.yaml:\n%s", got)
	}
	// Saving back models, default_model, and ignored must also leave config.yaml unchanged.
	if err := cfg.Change(entry.GetSection()+".models", []any{"a1", "${ACME_MODEL}"}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Change(entry.GetSection()+".ignored", []any{"${ACME_SOURCE}"}); err != nil {
		t.Fatal(err)
	}
	if got := reread(t, path); got != before {
		t.Fatalf("saving shown lists modified config.yaml:\n%s", got)
	}
	// Writing a new URL with a variable reference expands it for validation while storing it unexpanded.
	if err := cfg.Change(entry.GetSection()+".base_url", "https://${ACME_HOST}/v2"); err != nil {
		t.Fatal(err)
	}
	if got, want := reread(t, path), replaced(t, before, "${ACME_HOST}/v1", "${ACME_HOST}/v2"); got != want {
		t.Fatalf("updated base_url:\n%s\nwant:\n%s", got, want)
	}
	if err := cfg.Change(entry.GetSection()+".base_url", "https://${ACME_NOWHERE}/v1"); err == nil || !strings.Contains(err.Error(), "ACME_NOWHERE is not set") {
		t.Fatalf("expected error for unset variable, got: %v", err)
	}
	// Renaming with the shown display name preserves the variable reference while deriving the key from the expanded name.
	before = reread(t, path)
	renamed, err := s.Rename(ctx, &providerv1.RenameRequest{Profile: "default", Provider: "acme", Title: entry.GetDisplayName()})
	if err != nil {
		t.Fatal(err)
	}
	if moved := renamed.GetProvider(); moved.GetName() != "acme-team-models" || moved.GetDisplayName() != "${ACME_TEAM} models" {
		t.Fatalf("renamed to %q (display %q)", moved.GetName(), moved.GetDisplayName())
	}
	if got, want := reread(t, path), replaced(t, before, "\n  acme:\n    type", "\n  acme-team-models:\n    type", "\n    acme:\n      _default",
		"\n    acme-team-models:\n      _default"); got != want {
		t.Fatalf("after rename:\n%s\nwant:\n%s", got, want)
	}
	// Saving back a limit preserves its references.
	before = reread(t, path)
	limits, err := s.Limits(ctx, &providerv1.LimitsRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetLimit(ctx, &providerv1.SetLimitRequest{Profile: "default", Limit: limits.GetLimits()[0]}); err != nil {
		t.Fatal(err)
	}
	if got := reread(t, path); got != before {
		t.Fatalf("saving shown limit modified config.yaml:\n%s", got)
	}
}

func TestRenamesThroughTheGuards(t *testing.T) {
	_, cfg, path := serving(t)
	referenced(t)
	before := filed(t, cfg, path, `providers:
  # (primary provider)
  acme:
    type: acme
    title: Acme main # shown in lists
    account: work
    accounts:
      # (first account)
      work:
        title: Work
        key_env: ${ACME_SOURCE}
  # (spare provider)
  other:
    type: acme
models:
  overrides:
    # (primary provider limits)
    acme:
      _default:
        supports_tools: true # set by hand
`)
	// Renaming a provider updates its key in place along with referencing overrides.
	if err := cfg.Rename("providers.acme", "team"); err != nil {
		t.Fatal(err)
	}
	if got, want := reread(t, path), replaced(t, before, "\n  acme:\n", "\n  team:\n", "\n    acme:\n", "\n    team:\n"); got != want {
		t.Fatalf("after provider rename:\n%s\nwant:\n%s", got, want)
	}
	// Renaming an account updates its key in place along with the provider's selected account.
	before = reread(t, path)
	if err := cfg.Rename("providers.team.accounts.work", "office"); err != nil {
		t.Fatal(err)
	}
	if got, want := reread(t, path), replaced(t, before, "\n      work:\n", "\n      office:\n", "account: work", "account: office"); got != want {
		t.Fatalf("after account rename:\n%s\nwant:\n%s", got, want)
	}
	// Renaming a limits entry moves it to the target provider in place.
	before = reread(t, path)
	if err := cfg.Rename(modelsconfig.Overrides+".team", "other"); err != nil {
		t.Fatal(err)
	}
	if got, want := reread(t, path), replaced(t, before, "\n    team:\n", "\n    other:\n"); got != want {
		t.Fatalf("after limits rename:\n%s\nwant:\n%s", got, want)
	}
	// Invalid renames fail without modifying config.yaml.
	before = reread(t, path)
	for _, refused := range []struct{ key, to string }{
		{modelsconfig.Overrides + ".other", "nobody"},
		{modelsconfig.Overrides, "limits"},
		{"providers.team", "Not a key"},
		{"providers.team", "other"},
		{"providers.team.title", "name"},
		{"providers.team.accounts", "logins"},
		{"providers.team.accounts.office", "Not a key"},
		{"providers.nobody", "someone"},
	} {
		if err := cfg.Rename(refused.key, refused.to); err == nil {
			t.Fatalf("%s unexpectedly renamed to %s", refused.key, refused.to)
		}
		if got := reread(t, path); got != before {
			t.Fatalf("failed rename of %s modified config.yaml:\n%s", refused.key, got)
		}
	}
}
