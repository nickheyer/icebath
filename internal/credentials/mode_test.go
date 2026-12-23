package credentials

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

type hybridSpecs struct{}

func (hybridSpecs) Specs() []provider.Spec {
	return []provider.Spec{
		{
			Name:           "hybrid",
			DisplayName:    "Hybrid",
			BaseURL:        "https://hybrid.invalid/v1",
			Mode:           provider.ModeChatCompletions,
			Auth:           provider.AuthAPIKey,
			ProcessCommand: "hybrid-cli",
			ProcessArgs:    []string{"--acp", "--stdio"},
			Route: func(route provider.Route, _ config.View) provider.Route {
				if route.Mode == provider.ModeACP {
					route.BaseURL = "acp://hybrid"
					route.Auth = provider.AuthOAuth
				}
				return route
			},
		},
		{
			Name:        "borrowed-http",
			DisplayName: "Borrowed HTTP",
			BaseURL:     "https://borrowed.invalid/v1",
			Mode:        provider.ModeAnthropicMessages,
			Auth:        provider.AuthAPIKey,
		},
	}
}

type hybridSource struct{}

func (hybridSource) Credential(account Account) (Credential, bool) {
	switch account.Spec() {
	case "hybrid":
		if account.Program() == "Hybrid CLI" {
			return Credential{BaseURL: "acp://hybrid", Auth: provider.AuthOAuth, Origin: External, Source: "/usr/bin/hybrid-cli", Program: true}, true
		}
		return account.Lookup(providerconfig.APIKeyField)
	case "borrowed-http":
		if account.Program() == "External CLI" {
			return Credential{APIKey: "oauth-token-1", Auth: provider.AuthOAuth, Origin: External, Source: "External CLI"}, true
		}
	}
	return Credential{}, false
}

func TestModeReturnsACPForProgramAccount(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	cfg := config.New(filepath.Join(dir, "icebath"))
	providers := provider.New(cfg)
	providers.Register(hybridSpecs{})
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	settings := cfg.In("default")

	if _, err := providers.Add(settings, "hybrid", "", "", ""); err != nil {
		t.Fatal(err)
	}
	keyAcct, err := providers.Connect(settings, "hybrid", "", "Token", "", map[string]any{providerconfig.APIKeyField: "key-synthetic-1"})
	if err != nil {
		t.Fatal(err)
	}
	cliAcct, err := providers.Connect(settings, "hybrid", "", "CLI", "", map[string]any{providerconfig.Program: "Hybrid CLI"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := providers.Add(settings, "borrowed-http", "", "", ""); err != nil {
		t.Fatal(err)
	}
	httpAcct, err := providers.Connect(settings, "borrowed-http", "", "Borrowed", "", map[string]any{providerconfig.Program: "External CLI"})
	if err != nil {
		t.Fatal(err)
	}

	creds := New()
	creds.Keep(cfg)
	creds.Register(hybridSource{})
	t.Cleanup(func() { creds.Close() })

	hybrid, ok := providers.Instance(settings, "hybrid")
	if !ok {
		t.Fatal("missing hybrid instance")
	}
	if err := hybrid.Settings.Set(providerconfig.OnExhausted, providerconfig.Rotate); err != nil {
		t.Fatal(err)
	}
	hybrid, _ = providers.Instance(settings, "hybrid")

	// Token account stays on chat completions.
	tokenRoute, err := creds.Route(context.Background(), hybrid, "model-a", NewSeat("", map[string]string{"hybrid": keyAcct}, nil))
	if err != nil {
		t.Fatalf("Route(token) error = %v", err)
	}
	if tokenRoute.Mode != provider.ModeChatCompletions || tokenRoute.BaseURL != "https://hybrid.invalid/v1" {
		t.Fatalf("token route = (%q, %q), want (%q, %q)", tokenRoute.Mode, tokenRoute.BaseURL, provider.ModeChatCompletions, "https://hybrid.invalid/v1")
	}
	if got := creds.Mode(context.Background(), hybrid, tokenRoute); got != provider.ModeChatCompletions {
		t.Fatalf("Mode(token) = %q, want %q", got, provider.ModeChatCompletions)
	}

	// Program account switches to ACP mode and its ACP base URL.
	cliRoute, err := creds.Route(context.Background(), hybrid, "model-a", NewSeat("", map[string]string{"hybrid": cliAcct}, nil))
	if err != nil {
		t.Fatalf("Route(cli) error = %v", err)
	}
	if cliRoute.Mode != provider.ModeACP || cliRoute.BaseURL != "acp://hybrid" {
		t.Fatalf("cli route = (%q, %q), want (%q, %q)", cliRoute.Mode, cliRoute.BaseURL, provider.ModeACP, "acp://hybrid")
	}
	if got := creds.Mode(context.Background(), hybrid, cliRoute); got != provider.ModeACP {
		t.Fatalf("Mode(cli) = %q, want %q", got, provider.ModeACP)
	}

	// Borrowed-CLI OAuth accounts on HTTP specs do not switch to ACP mode.
	borrowed, ok := providers.Instance(settings, "borrowed-http")
	if !ok {
		t.Fatal("missing borrowed-http instance")
	}
	borrowedRoute, err := creds.Route(context.Background(), borrowed, "model-b", NewSeat("", map[string]string{"borrowed-http": httpAcct}, nil))
	if err != nil {
		t.Fatalf("Route(borrowed) error = %v", err)
	}
	if borrowedRoute.Mode != provider.ModeAnthropicMessages {
		t.Fatalf("borrowed HTTP route mode = %q, want %q", borrowedRoute.Mode, provider.ModeAnthropicMessages)
	}
	if got := creds.Mode(context.Background(), borrowed, borrowedRoute); got != provider.ModeAnthropicMessages {
		t.Fatalf("Mode(borrowed) = %q, want %q", got, provider.ModeAnthropicMessages)
	}
}
