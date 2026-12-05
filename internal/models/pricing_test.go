package models

import (
	"context"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Kind billed as Microsoft Foundry is: its prices, priority's own, flex at half, and the share its Deployment type says
type foundry struct{}

func (foundry) Specs() []provider.Spec {
	return []provider.Spec{{Name: "foundry-test", BaseURL: "https://acme.services.ai.azure.com/openai/v1", Mode: provider.ModeCodexResponses,
		Auth: provider.AuthAPIKey, Settings: []config.Setting{{Key: "deployment", Title: "Deployment type", Default: ""}},
		Prices: provider.AzurePrices, TierPrices: provider.AzureTierPrices, TierShares: map[string]string{"flex": "0.5"},
		Billed: func(settings config.View, model string) string {
			return provider.AzureShare(settings.GetString("deployment"), model)
		}}}
}

// TestTheCostOfTheTierServed checks that a request is billed at the tier in its answer, using the Azure Retail Prices API meters from
// Dec 1, 2026: default at the standard prices, priority at the priority prices, flex at half the standard prices, input past 272K
// tokens at the long context prices, and not known where Microsoft does not meter that price. A Data Zone deployment is billed at its
// share, each figure from the Data Zone meter.
func TestTheCostOfTheTierServed(t *testing.T) {
	cfg := config.New(t.TempDir())
	p := provider.New(cfg)
	p.Register(foundry{})
	m := New(cfg, &p.Registry)
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Add(cfg, "foundry-test", "", "", ""); err != nil {
		t.Fatal(err)
	}
	// A request of the short context, a tenth of a million tokens each way, and one past the 272K tokens of input the long context starts at
	tenth := provider.Usage{Input: 100_000, Output: 100_000}
	million := provider.Usage{Input: 1_000_000, Output: 1_000_000}
	at := func(tier string, usage provider.Usage) provider.Usage {
		usage.Tier = tier
		return usage
	}
	cost := func(model string, usage provider.Usage) Cost {
		return m.Cost(context.Background(), cfg, provider.Route{Provider: "foundry-test", Spec: "foundry-test", Model: model}, usage)
	}
	cases := []struct {
		name, model string
		usage       provider.Usage
		want        string
	}{
		{"GPT-6 Sol served at standard, as the answer names it: Inp Std Gl 2.0, Opt 10.0", "gpt-6-sol", at("default", tenth), "1.2000"},
		{"GPT-6 Sol with no tier named", "gpt-6-sol", tenth, "1.2000"},
		{"GPT-6 Sol served at priority: 6-sol ShortCo Inp PP Gl 4.0, Opt 20.0", "gpt-6-sol", at("priority", tenth), "2.4000"},
		{"GPT-6 Sol served at flex", "gpt-6-sol", at("flex", tenth), "0.6000"},
		{"GPT-6 Sol at standard past 272K: LongCo Inp Std Gl 4.0, Opt 15.0", "gpt-6-sol", at("default", million), "19.0000"},
		{"GPT-6 Sol at flex past 272K, half the long context prices", "gpt-6-sol", at("flex", million), "9.5000"},
		{"GPT-6 Sol at priority past 272K: LongCo Inp PP Gl 8.0, Opt 30.0", "gpt-6-sol",
			at("priority", provider.Usage{Input: 300_000, Output: 1_000_000}), "32.4000"},
		{"GPT-5.4 at priority: 5.4 pp inp Gl 5.0, opt 30.0", "gpt-5.4", at("priority", tenth), "3.5000"},
		{"GPT-4.1 at priority: 4.1 pp inp Gl 0.0035 and opt 0.014 a thousand", "gpt-4.1", at("priority", million), "17.5000"},
		{"GPT-5.6 Sol's cache at priority: ShortCo Cd Inp PP Gl 0.8, Cd Wr 10.0", "gpt-5.6-sol",
			at("priority", provider.Usage{CacheRead: 100_000, CacheWrite: 100_000}), "1.0800"},
	}
	for _, c := range cases {
		got := cost(c.model, c.usage)
		if got.USD == nil || got.USD.FloatString(4) != c.want {
			t.Errorf("%s: %v (%s, %v), want %s", c.name, got.USD, got.Status, got.Notes, c.want)
		}
	}
	for _, c := range []struct {
		name, model string
		usage       provider.Usage
		note        string
	}{
		{"GPT-5.5 at priority past 272K, which no meter prices", "gpt-5.5", at("priority", provider.Usage{Input: 300_000}),
			"long-context pricing unavailable for model"},
		{"GPT-6 Luna, which priority processing has no meter for", "gpt-6-luna", at("priority", million), "priority pricing unavailable for model"},
	} {
		if got := cost(c.model, c.usage); got.Status != "unknown" || len(got.Notes) != 1 || got.Notes[0] != c.note {
			t.Errorf("%s: %v %s %v, want not known for %q", c.name, got.USD, got.Status, got.Notes, c.note)
		}
	}
	route := provider.Route{Provider: "foundry-test", Spec: "foundry-test", Model: "gpt-6-sol"}
	if flex, ok := m.TierPrice(cfg, route, "flex"); !ok || flex.Input != "1" || flex.Output != "5" {
		t.Errorf("flex of GPT-6 Sol is shown as %+v (%v)", flex, ok)
	}
	if err := cfg.Set("providers.foundry-test.deployment", provider.AzureZoneUS); err != nil {
		t.Fatal(err)
	}
	// 6-sol ShortCo Inp PP DZ 4.4 and Opt PP DZ 22.0 in eastus2
	if got := cost("gpt-6-sol", at("priority", tenth)); got.USD == nil || got.USD.FloatString(4) != "2.6400" {
		t.Errorf("GPT-6 Sol at priority in the US data zone: %v %v", got.USD, got.Notes)
	}
	if err := cfg.Set("providers.foundry-test.deployment", provider.AzureZoneEU); err != nil {
		t.Fatal(err)
	}
	// 6-sol ShortCo Inp PP DZ 4.8 and Opt PP DZ 24.0, 5.4 inp Dz 2.75 and opt Dz 16.5 in westeurope
	if got := cost("gpt-6-sol", at("priority", tenth)); got.USD == nil || got.USD.FloatString(4) != "2.8800" {
		t.Errorf("GPT-6 Sol at priority in the EU data zone: %v %v", got.USD, got.Notes)
	}
	if got := cost("gpt-5.4", at("default", tenth)); got.USD == nil || got.USD.FloatString(4) != "1.9250" {
		t.Errorf("GPT-5.4 at standard in the EU data zone: %v %v", got.USD, got.Notes)
	}
}
