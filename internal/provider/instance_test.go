package provider_test

import (
	"context"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

type specs struct{}

func (specs) Specs() []provider.Spec {
	return []provider.Spec{{Name: "acme", DisplayName: "Acme", BaseURL: "https://acme.test/v1", Mode: provider.ModeChatCompletions,
		Auth: provider.AuthAPIKey, Aliases: []string{"acme-ai"}}}
}

func setup(t *testing.T) (*config.Config, *provider.Provider, *credentials.Credentials) {
	t.Helper()
	cfg := config.New(t.TempDir())
	p := provider.New(cfg)
	p.Register(specs{})
	creds := credentials.New()
	creds.Register(credentials.Keyed{Provider: "acme", Variables: []string{"ICEBATH_TEST_ACME_KEY"}})
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return cfg, p, creds
}

func TestInstancesOfOneKind(t *testing.T) {
	cfg, p, _ := setup(t)
	first, err := p.Add(cfg, "acme-ai", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	second, err := p.Add(cfg, "acme", "", "Acme two", "")
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != "acme" || second.ID != "acme-two" || second.Label() != "Acme two" {
		t.Fatalf("added %q and %q (%q)", first.ID, second.ID, second.Label())
	}
	if err := cfg.Set("providers.acme-two.base_url", "https://other.test"); err != nil {
		t.Fatal(err)
	}
	if got, _ := p.Instance(cfg, "acme-two"); got.Spec.BaseURL != "https://other.test" {
		t.Fatalf("base URL of the second is %q", got.Spec.BaseURL)
	}
	// A kind names no model, so a provider's default model is empty until its setting names one
	if got, _ := p.Instance(cfg, "acme"); got.Spec.BaseURL != "https://acme.test/v1" || got.Model.Read != "" {
		t.Fatalf("the first lost its defaults: %+v, default model %q", got.Spec, got.Model.Read)
	}
	if err := cfg.Set("providers.acme.default_model", "model-a"); err != nil {
		t.Fatal(err)
	}
	if got, _ := p.Instance(cfg, "acme"); got.Model.Read != "model-a" {
		t.Fatalf("the default model setting reads as %q", got.Model.Read)
	}
	// An alias typed at input finds the first of its kind. A stored name is an id alone, so an alias there finds nothing
	if got, ok := p.Named(cfg, "acme-ai"); !ok || got.ID != "acme" {
		t.Fatal("an alias doesn't find the first of its kind")
	}
	if _, ok := p.Instance(cfg, "acme-ai"); ok {
		t.Fatal("an alias stored as a provider's name found a provider")
	}
	if _, ok := cfg.Section("providers.acme-two"); !ok {
		t.Fatal("no settings section for the second")
	}
	if _, err := p.Remove(context.Background(), cfg, "acme-two"); err != nil {
		t.Fatal(err)
	}
	if len(p.Instances(cfg)) != 1 {
		t.Fatal("removed provider is still there")
	}
}

func TestAccounts(t *testing.T) {
	cfg, p, creds := setup(t)
	if _, err := p.Add(cfg, "acme", "", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("providers.acme.default_model", "model-a"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ICEBATH_TEST_ACME_KEY", "from-env")
	instance, _ := p.Instance(cfg, "acme")
	if route, err := creds.Route(context.Background(), instance, "", nil); err != nil || route.APIKey != "from-env" || route.Model != "model-a" {
		t.Fatalf("with no account: %+v %v", route, err)
	}
	work, err := p.Connect(cfg, "acme", "", "Work", "", map[string]any{providerconfig.APIKeyField: "work-key"})
	if err != nil {
		t.Fatal(err)
	}
	home, err := p.Connect(cfg, "acme", "", "", "", map[string]any{providerconfig.APIKeyField: "home-key"})
	if err != nil {
		t.Fatal(err)
	}
	if work != "work" || home != "api-key" {
		t.Fatalf("accounts named %q and %q", work, home)
	}
	instance, _ = p.Instance(cfg, "acme")
	if route, _ := creds.Route(context.Background(), instance, "", nil); route.APIKey != "work-key" {
		t.Fatalf("first account added isn't in use: %q", route.APIKey)
	}
	if err := p.UseAccount(cfg, "acme", "api-key"); err != nil {
		t.Fatal(err)
	}
	instance, _ = p.Instance(cfg, "acme")
	if route, _ := creds.Route(context.Background(), instance, "", nil); route.APIKey != "home-key" {
		t.Fatalf("switched account gives %q", route.APIKey)
	}
	if _, err := p.RemoveAccount(context.Background(), cfg, "acme", "api-key"); err != nil {
		t.Fatal(err)
	}
	instance, _ = p.Instance(cfg, "acme")
	if instance.Account != "work" {
		t.Fatalf("after removing the one in use, %q is", instance.Account)
	}
}
