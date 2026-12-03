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
	return []provider.Spec{{Name: "acme", DisplayName: "Acme", BaseURL: "https://acme.test/v1", DefaultModel: "a1", Mode: provider.ModeChatCompletions,
		Auth: provider.AuthAPIKey}}
}

// The service of the providers of a profile of the test's kind, its guards taking the writes and renames a person asks for; with the
// settings and the path of the profile's config.yaml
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

// Writes the file by hand, then has icebath write it once with what it holds, so the text a change is compared with is as icebath writes
// what it does not change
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

// The text with each old part put in its new one, each of which the text holds once
func replaced(t *testing.T, text string, pairs ...string) string {
	t.Helper()
	for i := 0; i+1 < len(pairs); i += 2 {
		if n := strings.Count(text, pairs[i]); n != 1 {
			t.Fatalf("the file holds %q %d times:\n%s", pairs[i], n, text)
		}
		text = strings.Replace(text, pairs[i], pairs[i+1], 1)
	}
	return text
}

// A provider whose settings reference variables in what is shown of it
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
  catalog:
    providers:
      acme:
        url: https://${ACME_HOST}/catalog.json
  overrides:
    acme:
      _default:
        model_family: ${ACME_FAMILY}
`

// The variables the provider's settings reference, each set to a value that is never to be shown
func referenced(t *testing.T) {
	t.Setenv("ACME_HOST", "acme.example")
	t.Setenv("ACME_TEAM", "Platform")
	t.Setenv("ACME_MODEL", "a2")
	t.Setenv("ACME_EXHAUSTED", "rotate")
	t.Setenv("ACME_SOURCE", "ACME_SECRET_SOURCE")
	t.Setenv("ACME_FAMILY", "claude-sonnet")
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
		t.Fatalf("shown as %q", entry.GetDisplayName())
	case entry.GetBaseUrl() != "https://${ACME_HOST}/v1":
		t.Fatalf("its address is shown as %q", entry.GetBaseUrl())
	case entry.GetDefaultModel() != "${ACME_MODEL}":
		t.Fatalf("its default model is shown as %q", entry.GetDefaultModel())
	case !slices.Equal(entry.GetModels(), []string{"a1", "${ACME_MODEL}"}):
		t.Fatalf("its models are shown as %v", entry.GetModels())
	case entry.GetOnExhausted() != "${ACME_EXHAUSTED}":
		t.Fatalf("what it does when an account runs out is shown as %q", entry.GetOnExhausted())
	case !slices.Equal(entry.GetIgnored(), []string{"${ACME_SOURCE}"}):
		t.Fatalf("what it leaves out is shown as %v", entry.GetIgnored())
	case len(entry.GetAccounts()) != 1 || entry.GetAccounts()[0].GetTitle() != "${ACME_TEAM} work" || entry.GetAccounts()[0].GetKeyEnv() != "${ACME_SOURCE}":
		t.Fatalf("its account is shown as %v", entry.GetAccounts())
	}
	// No variable's value is told anywhere in what the listing gives
	text, err := protojson.Marshal(listed)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"acme.example", "Platform", "ACME_SECRET_SOURCE"} {
		if strings.Contains(string(text), value) {
			t.Fatalf("the listing tells %q:\n%s", value, text)
		}
	}
	// Nor do the limits and the catalogs of single kinds
	limits, err := s.Limits(ctx, &providerv1.LimitsRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if len(limits.GetLimits()) != 1 || limits.GetLimits()[0].GetFamily() != "${ACME_FAMILY}" || limits.GetLimits()[0].GetProviderTitle() != "${ACME_TEAM} models" {
		t.Fatalf("the limits are shown as %v", limits.GetLimits())
	}
	catalogs, err := s.Catalogs(ctx, &providerv1.CatalogsRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if len(catalogs.GetCatalogs()) != 1 || catalogs.GetCatalogs()[0].GetAddress() != "https://${ACME_HOST}/catalog.json" {
		t.Fatalf("the catalogs are shown as %v", catalogs.GetCatalogs())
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
	// The address the page shows, saved back as it is through the settings, leaves the file as it was
	if err := cfg.Change(entry.GetSection()+".base_url", entry.GetBaseUrl()); err != nil {
		t.Fatal(err)
	}
	if got := reread(t, path); got != before {
		t.Fatalf("the address saved back as shown changed the file:\n%s", got)
	}
	// So do the models, the default model and the places it leaves out
	if err := cfg.Change(entry.GetSection()+".models", []any{"a1", "${ACME_MODEL}"}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Change(entry.GetSection()+".ignored", []any{"${ACME_SOURCE}"}); err != nil {
		t.Fatal(err)
	}
	if got := reread(t, path); got != before {
		t.Fatalf("the lists saved back as shown changed the file:\n%s", got)
	}
	// An address with a reference typed anew is checked as it reads and kept as typed
	if err := cfg.Change(entry.GetSection()+".base_url", "https://${ACME_HOST}/v2"); err != nil {
		t.Fatal(err)
	}
	if got, want := reread(t, path), replaced(t, before, "${ACME_HOST}/v1", "${ACME_HOST}/v2"); got != want {
		t.Fatalf("the address typed anew reads\n%s\nrather than\n%s", got, want)
	}
	if err := cfg.Change(entry.GetSection()+".base_url", "https://${ACME_NOWHERE}/v1"); err == nil || !strings.Contains(err.Error(), "ACME_NOWHERE is not set") {
		t.Fatalf("an address of a variable not set: %v", err)
	}
	// The name the page shows, given back as it is, keeps its reference; the key follows what it says as written
	before = reread(t, path)
	renamed, err := s.Rename(ctx, &providerv1.RenameRequest{Profile: "default", Provider: "acme", Title: entry.GetDisplayName()})
	if err != nil {
		t.Fatal(err)
	}
	if moved := renamed.GetProvider(); moved.GetName() != "acme-team-models" || moved.GetDisplayName() != "${ACME_TEAM} models" {
		t.Fatalf("renamed to %q, shown as %q", moved.GetName(), moved.GetDisplayName())
	}
	if got, want := reread(t, path), replaced(t, before, "\n  acme:\n    type", "\n  acme-team-models:\n    type", "\n    acme:\n      _default",
		"\n    acme-team-models:\n      _default"); got != want {
		t.Fatalf("renamed, the file reads\n%s\nrather than\n%s", got, want)
	}
	// A limit saved back as shown keeps the reference in it
	before = reread(t, path)
	limits, err := s.Limits(ctx, &providerv1.LimitsRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetLimit(ctx, &providerv1.SetLimitRequest{Profile: "default", Limit: limits.GetLimits()[0]}); err != nil {
		t.Fatal(err)
	}
	if got := reread(t, path); got != before {
		t.Fatalf("the limit saved back as shown changed the file:\n%s", got)
	}
}

func TestRenamesThroughTheGuards(t *testing.T) {
	_, cfg, path := serving(t)
	referenced(t)
	before := filed(t, cfg, path, `providers:
  # the main one
  acme:
    type: acme
    title: Acme main # shown in lists
    account: work
    accounts:
      # the first account
      work:
        title: Work
        key_env: ${ACME_SOURCE}
  # the spare one
  other:
    type: acme
models:
  overrides:
    # limits of the main one
    acme:
      _default:
        model_family: ${ACME_FAMILY} # read from the environment
`)
	// A provider renamed through the settings is kept under the new key in place, its title as it is, what named it following it
	if err := cfg.Rename("providers.acme", "team"); err != nil {
		t.Fatal(err)
	}
	if got, want := reread(t, path), replaced(t, before, "\n  acme:\n", "\n  team:\n", "\n    acme:\n", "\n    team:\n"); got != want {
		t.Fatalf("renamed, the file reads\n%s\nrather than\n%s", got, want)
	}
	// So is an account, the provider's choice of it following it
	before = reread(t, path)
	if err := cfg.Rename("providers.team.accounts.work", "office"); err != nil {
		t.Fatal(err)
	}
	if got, want := reread(t, path), replaced(t, before, "\n      work:\n", "\n      office:\n", "account: work", "account: office"); got != want {
		t.Fatalf("the account renamed, the file reads\n%s\nrather than\n%s", got, want)
	}
	// Limits renamed to another provider are checked under it and moved in place
	before = reread(t, path)
	if err := cfg.Rename(modelsconfig.Overrides+".team", "other"); err != nil {
		t.Fatal(err)
	}
	if got, want := reread(t, path), replaced(t, before, "\n    team:\n", "\n    other:\n"); got != want {
		t.Fatalf("the limits renamed, the file reads\n%s\nrather than\n%s", got, want)
	}
	// What can't be renamed is refused and changes nothing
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
			t.Fatalf("%s renamed to %s", refused.key, refused.to)
		}
		if got := reread(t, path); got != before {
			t.Fatalf("refused, the rename of %s changed the file:\n%s", refused.key, got)
		}
	}
}
