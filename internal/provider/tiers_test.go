package provider_test

import (
	"maps"
	"reflect"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// The slow tier's word and its value on each vendor's wire, from the vendors' pages fetched on Dec 1, 2026: OpenAI's own API takes
// service_tier flex for its GPT and o models but GPT-6.2 Astra and GPT-6.2 Sol; no other route the tree knows the value of is sent one
func TestSlowTierPerVendor(t *testing.T) {
	if tier, err := provider.Tier("slow"); err != nil || tier != "flex" || !provider.StaticTier(tier) || provider.TierWord(tier) != "slow" {
		t.Fatalf("slow is the tier %q (%v), asked with every request %v, said as %q", tier, err, provider.StaticTier(tier),
			provider.TierWord(tier))
	}
	flex := map[string]any{"service_tier": "flex"}
	cases := []struct {
		name, model, kind, base string
		want                    map[string]any
	}{
		{"OpenAI's own API", "gpt-5.5", "openai-api", "https://api.openai.com/v1", flex},
		{"an o model with no address said", "o3", "openai", "", flex},
		{"GPT-6.2 Sol, which OpenAI names as having none", "gpt-6.2-sol", "openai-api", "https://api.openai.com/v1", nil},
		{"GPT-6.2 Astra", "openai/gpt-6.2-astra", "openai-api", "", nil},
		{"a Codex model", "gpt-5.3-codex", "openai-api", "https://api.openai.com/v1", nil},
		{"an OpenAI model through a router", "openai/gpt-5.5", "openrouter", "https://openrouter.ai/api/v1", nil},
		{"the ChatGPT backend", "gpt-5.5", "openai-codex", "https://chatgpt.com/backend-api/codex", nil},
		{"a Claude model", "claude-opus-4-8", "anthropic", "https://api.anthropic.com", nil},
	}
	for _, c := range cases {
		if got := provider.TierFields(c.model, c.kind, c.base, "flex"); !maps.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	// The faster tiers go as they did, on the models Anthropic's fast mode page names, and no other
	if got := provider.TierFields("claude-opus-5-5", "anthropic", "", "priority"); got["speed"] != "fast" {
		t.Fatalf("fast on Claude asks %v", got)
	}
	if got := provider.TierFields("claude-fable-5-2", "anthropic", "https://api.anthropic.com", "priority"); got["speed"] != "fast" {
		t.Fatalf("fast on Claude Fable 5.2 asks %v", got)
	}
	if got := provider.TierFields("claude-opus-4-8", "anthropic", "", "priority"); got != nil {
		t.Fatalf("Claude Opus 4.8, which has no fast mode, asks %v", got)
	}
}

// The rows of the platforms that sell a model's tiers themselves, from their pages fetched on Dec 1, 2026: Google's Gemini API (flex and
// priority, its native API alone), Amazon Bedrock (serviceTier of Converse, Claude left out), Microsoft Foundry (the OpenAI models of its
// two lists, Claude's fast deployments), Vertex AI (Claude fast where Google's platform serves it)
func TestTheTiersOfEachPlatform(t *testing.T) {
	native, compatible := "https://generativelanguage.googleapis.com/v1beta", "https://generativelanguage.googleapis.com/v1beta/openai"
	foundry, vertex := "https://acme.services.ai.azure.com/openai/v1", "https://us-east5-aiplatform.googleapis.com/v1"
	cases := []struct {
		name, model, kind, base, tier string
		want                          map[string]any
	}{
		{"Gemini 4 Hydrogen at flex", "gemini-4-hydrogen", "gemini", "", "flex", map[string]any{"service_tier": "flex"}},
		{"Gemini 3.8 Flash at priority on the native API", "models/gemini-3.8-flash", "gemini", native, "priority",
			map[string]any{"service_tier": "priority"}},
		{"Gemini 2.5 Flash-Lite told by its host", "gemini-2.5-flash-lite", "", native, "flex", map[string]any{"service_tier": "flex"}},
		{"a Gemini model the guides do not list", "gemini-2.0-flash", "gemini", native, "flex", nil},
		{"Gemini through its OpenAI compatible surface", "gemini-4-hydrogen", "gemini", compatible, "flex", nil},
		{"Gemini has no ultrafast", "gemini-4-carbon", "gemini", "", "ultrafast", nil},
		{"gpt-oss on Bedrock at flex", "openai.gpt-oss-120b-1:0", "bedrock", "", "flex", map[string]any{"serviceTier": map[string]any{"type": "flex"}}},
		{"Nova Pro on Bedrock at priority", "us.amazon.nova-pro-v1:0", "", "https://bedrock-runtime.us-east-1.amazonaws.com", "priority",
			map[string]any{"serviceTier": map[string]any{"type": "priority"}}},
		{"Claude on Bedrock", "us.anthropic.claude-opus-5-5", "bedrock", "", "flex", nil},
		{"Bedrock has no ultrafast", "openai.gpt-oss-20b-1:0", "bedrock", "", "ultrafast", nil},
		{"GPT-5.6 Sol on Foundry at flex", "gpt-5.6-sol", "azure-foundry", foundry, "flex", map[string]any{"service_tier": "flex"}},
		{"GPT-5.5 on Foundry, not on the flex list", "gpt-5.5", "azure-foundry", foundry, "flex", nil},
		{"GPT-5.5 on Foundry at priority", "gpt-5.5", "", foundry, "priority", map[string]any{"service_tier": "priority"}},
		{"GPT-6 Luna on Foundry, not on the priority list", "gpt-6-luna", "azure-foundry", foundry, "priority", nil},
		{"Claude Opus 5.5 fast on Foundry", "claude-opus-5-5", "azure-foundry", foundry, "priority", map[string]any{"model": "claude-opus-5-5-fast"}},
		{"Claude Opus 5, no fast deployment on Foundry", "claude-opus-5", "azure-foundry", foundry, "priority", nil},
		{"Claude Fable 5.2 fast on Vertex AI", "claude-fable-5-2", "vertex", vertex, "priority", map[string]any{"speed": "fast"}},
		{"Claude Opus 5.5 on Vertex AI, fast on Anthropic's platform alone", "claude-opus-5-5", "vertex", vertex, "priority", nil},
		{"Gemini on Vertex AI", "gemini-4-hydrogen", "vertex", vertex, "flex", nil},
	}
	for _, c := range cases {
		if got := provider.TierFields(c.model, c.kind, c.base, c.tier); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// Every shape of a tier the table writes is read back as the tier it asks, and taken out whole, a model of the person's own kept
func TestTheShapesOfATier(t *testing.T) {
	shapes := map[string]map[string]any{
		"flex":     {"serviceTier": map[string]any{"type": "flex"}, "top_k": 3},
		"priority": {"model": "claude-mythos-5-2-fast"},
	}
	for want, extra := range shapes {
		if got := provider.AskedTier(extra); got != want || !provider.NamesTier(extra) {
			t.Errorf("%v asks %q (named %v), want %q", extra, got, provider.NamesTier(extra), want)
		}
		if left := provider.WithoutTier(extra); provider.NamesTier(left) || provider.AskedTier(left) != "" {
			t.Errorf("%v keeps a tier: %v", extra, left)
		}
	}
	if left := provider.WithoutTier(map[string]any{"model": "my-deployment", "service_tier": "flex"}); left["model"] != "my-deployment" ||
		provider.NamesTier(left) {
		t.Errorf("a model of the person's own is let go of, or the tier kept: %v", left)
	}
	if provider.NamesTier(map[string]any{"top_k": 3}) {
		t.Error("fields that name no tier are said to")
	}
}

// Microsoft Foundry's priority processing, priced model by model as the meters of the Azure Retail Prices API list it on Dec 1, 2026 ("PP"
// and "pp" in their names, Global standard), each beside its standard price, never one multiple of it: the models a request asks it of by
// the Learn page's list, and those a deployment set to priority serves it to; GPT-5.5 with no long context price; the Data Zone shares
func TestTheFoundryPriorityTierIsPriced(t *testing.T) {
	cases := []struct {
		model                           string
		input, output, cached, standard string
		// On the Learn page's list, so a request asks it
		asked bool
	}{
		{"gpt-6-sol", "4.00", "20.00", "0.40", "2.00", true},
		{"gpt-5.6-sol", "8.00", "40.00", "0.80", "4.00", true},
		{"gpt-5.6-terra", "4.00", "24.00", "0.40", "2.00", true},
		{"gpt-5.6-luna", "0.40", "2.40", "0.04", "0.20", false},
		{"gpt-5.5", "12.50", "75.00", "1.25", "5.00", true},
		{"gpt-5.4", "5.00", "30.00", "0.50", "2.50", true},
		{"gpt-5.4-mini", "1.50", "9.00", "0.15", "0.75", true},
		{"gpt-5.3-codex", "3.50", "28.00", "0.35", "1.75", false},
		{"gpt-5.2", "3.50", "28.00", "0.35", "1.75", true},
		{"gpt-5.1", "2.50", "20.00", "0.25", "1.25", true},
		{"gpt-5", "2.50", "20.00", "0.25", "1.25", false},
		{"gpt-5-mini", "0.45", "3.60", "0.045", "0.25", false},
		{"gpt-4.1", "3.50", "14.00", "0.875", "2.00", true},
		{"gpt-4.1-mini", "0.70", "2.80", "0.175", "0.40", false},
	}
	foundry := "https://acme.services.ai.azure.com/openai/v1"
	for _, c := range cases {
		priority, standard := provider.AzureTierPrices["priority"][c.model], provider.AzurePrices[c.model]
		if priority.Input != c.input || priority.Output != c.output || priority.CacheRead != c.cached || standard.Input != c.standard {
			t.Errorf("%s: priority %s, %s, %s and standard %s, want %s, %s, %s and %s", c.model, priority.Input, priority.Output,
				priority.CacheRead, standard.Input, c.input, c.output, c.cached, c.standard)
		}
		if asked := len(provider.TierFields(c.model, "azure-foundry", foundry, "priority")) > 0; asked != c.asked {
			t.Errorf("%s: priority asked %v, want %v", c.model, asked, c.asked)
		}
	}
	if long := provider.AzureTierPrices["priority"]["gpt-6-sol"]; long.Threshold != 272000 || long.Above == nil || long.Above.Input != "8.00" ||
		long.Above.Output != "30.00" || long.Above.CacheWrite != "10.00" {
		t.Errorf("GPT-6 Sol at priority past 272K tokens: %+v", long.Above)
	}
	if long := provider.AzureTierPrices["priority"]["gpt-5.5"]; long.Threshold != 272000 || long.Above == nil || long.Above.Input != "" {
		t.Errorf("GPT-5.5 at priority past 272K tokens, which no meter prices, is priced %+v", long.Above)
	}
	for _, c := range []struct{ deployment, model, want string }{
		{provider.AzureGlobal, "gpt-6-sol", ""}, {provider.AzureZoneUS, "gpt-6-sol", "1.1"}, {provider.AzureZoneUS, "gpt-4.1", "1.1"},
		{provider.AzureZoneEU, "gpt-6-sol", "1.2"}, {provider.AzureZoneEU, "gpt-6.1-sol", "1.2"}, {provider.AzureZoneEU, "gpt-5.4", "1.1"},
	} {
		if got := provider.AzureShare(c.deployment, c.model); got != c.want {
			t.Errorf("%s in %q bills at %q, want %q", c.model, c.deployment, got, c.want)
		}
	}
}

// Gemini Flash's prices change on January 1, 2027, as its pricing page says: those of the day the price is asked hold
func TestAPriceAtItsMoment(t *testing.T) {
	price := provider.GeminiPrices["gemini-3.8-flash"]
	if got := price.At(time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)).Input; got != "0.75" {
		t.Errorf("Dec 31, 2026: %s, want 0.75", got)
	}
	if got := price.At(time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)); got.Input != "1.50" || got.Output != "7.50" || got.Then != nil {
		t.Errorf("Jan 1, 2027: %+v, want 1.50 and 7.50 with nothing after", got)
	}
	if got := provider.GeminiTierPrices["flex"]["gemini-3.6-flash"].At(time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)).Input; got != "0.75" {
		t.Errorf("flex of Gemini 3.6 Flash in 2027: %s, want 0.75", got)
	}
}
