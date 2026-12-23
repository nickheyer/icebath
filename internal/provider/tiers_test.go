package provider_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// TestTierWords checks tier name parsing, per-request tier predicates, and display labels.
func TestTierWords(t *testing.T) {
	if tier, err := provider.Tier("slow"); err != nil || tier != "flex" || !provider.StaticTier(tier) || provider.TierWord(tier) != "slow" {
		t.Fatalf("Tier(slow) = %q (%v), static=%v, word=%q", tier, err, provider.StaticTier(tier),
			provider.TierWord(tier))
	}
	if tier, err := provider.Tier("fast"); err != nil || tier != "priority" || provider.TierWord(tier) != "fast" {
		t.Fatalf("Tier(fast) = %q (%v)", tier, err)
	}
	if _, err := provider.Tier("warp"); err == nil {
		t.Fatal("expected error for unknown tier")
	}
	for name, want := range map[string]string{"fast": "priority", "priority": "priority", "ultrafast": "ultrafast", "flex": "flex", "slow": "flex",
		"pro": "", "auto": ""} {
		if got := provider.TierOfMode(name); got != want {
			t.Errorf("TierOfMode(%q) = %q, want %q", name, got, want)
		}
	}
}

// TestTierFieldsFromFacts checks TierFields for listed modes and fallback API fields.
func TestTierFieldsFromFacts(t *testing.T) {
	listed := provider.Facts{ID: "model-a", Modes: map[string]provider.Mode{
		"fast": {Body: map[string]any{"speed": "fast"}, Headers: map[string]string{"x-mode": "fast-preview"}},
		"flex": {Body: map[string]any{"service_tier": "flex"}},
	}}
	unknown := provider.Facts{ID: "model-b"}
	cases := []struct {
		name  string
		facts provider.Facts
		mode  provider.APIMode
		tier  string
		want  map[string]any
	}{
		{"listed fast mode with header", listed, provider.ModeAnthropicMessages, "priority",
			map[string]any{"speed": "fast", "extra_headers": map[string]any{"x-mode": "fast-preview"}}},
		{"listed flex mode", listed, provider.ModeChatCompletions, "flex", map[string]any{"service_tier": "flex"}},
		{"unlisted tier fallback", listed, provider.ModeChatCompletions, "ultrafast", map[string]any{"service_tier": "ultrafast"}},
		{"unknown model on chat completions", unknown, provider.ModeChatCompletions, "flex", map[string]any{"service_tier": "flex"}},
		{"unknown model on Responses", unknown, provider.ModeCodexResponses, "priority", map[string]any{"service_tier": "priority"}},
		{"unknown model on Bedrock Converse", unknown, provider.ModeBedrockConverse, "flex",
			map[string]any{"serviceTier": map[string]any{"type": "flex"}}},
		{"unknown model fast mode on Anthropic Messages", unknown, provider.ModeAnthropicMessages, "priority", map[string]any{"speed": "fast"}},
		{"ACP mode", unknown, provider.ModeACP, "priority", nil},
		{"non-static tier", unknown, provider.ModeChatCompletions, "auto", nil},
	}
	for _, c := range cases {
		if got := provider.TierFields(c.facts, c.mode, c.tier); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	if got := listed.Tiers(); !reflect.DeepEqual(got, []string{"priority", "flex"}) {
		t.Errorf("Tiers() = %v", got)
	}
}

// TestRefusedTiers checks tier refusal detection for direct tier refusals, field remedies, and Until expirations.
func TestRefusedTiers(t *testing.T) {
	cases := []struct {
		name    string
		refused map[string]string
		want    bool
	}{
		{"direct tier drop", map[string]string{provider.TierRefusal("flex"): provider.RemedyDrop}, true},
		{"field dropped", map[string]string{"service_tier": provider.RemedyDrop}, true},
		{"field restricted without tier", map[string]string{"service_tier": provider.OneOf("auto", "default")}, true},
		{"field allows tier", map[string]string{"service_tier": provider.OneOf("auto", "flex")}, false},
		{"future until cooldown", map[string]string{provider.TierRefusal("flex"): provider.Until(time.Now().Add(time.Hour))}, true},
		{"expired until cooldown", map[string]string{provider.TierRefusal("flex"): provider.Until(time.Now().Add(-time.Hour))}, false},
		{"different tier refused", map[string]string{provider.TierRefusal("priority"): provider.RemedyDrop}, false},
	}
	for _, c := range cases {
		facts := provider.Facts{ID: "model-a", Refused: c.refused}
		if got := facts.TierRefused(provider.ModeChatCompletions, "flex"); got != c.want {
			t.Errorf("%s: TierRefused = %v, want %v", c.name, got, c.want)
		}
		if asked := provider.TierFields(facts, provider.ModeChatCompletions, "flex") != nil; asked == c.want {
			t.Errorf("%s: TierFields non-nil = %v", c.name, asked)
		}
	}
}

// TestTheShapesOfATier checks tier extraction and removal for both standard tier fields and listed mode payloads.
func TestTheShapesOfATier(t *testing.T) {
	shapes := map[string]map[string]any{
		"flex":      {"serviceTier": map[string]any{"type": "flex"}, "top_k": 3},
		"priority":  {"speed": "fast"},
		"ultrafast": {"service_tier": "ultrafast"},
	}
	for want, extra := range shapes {
		if got := provider.AskedTier(extra); got != want || !provider.NamesTier(extra) {
			t.Errorf("%v AskedTier = %q (NamesTier=%v), want %q", extra, got, provider.NamesTier(extra), want)
		}
		if left := provider.WithoutTier(extra); provider.NamesTier(left) || provider.AskedTier(left) != "" {
			t.Errorf("WithoutTier(%v) retained tier: %v", extra, left)
		}
	}
	if provider.NamesTier(map[string]any{"top_k": 3}) {
		t.Error("NamesTier unexpectedly returned true")
	}
	facts := provider.Facts{ID: "model-a", Modes: map[string]provider.Mode{"fast": {Body: map[string]any{"routing": "quick"},
		Headers: map[string]string{"x-mode": "quick"}}}}
	extra := provider.TierFields(facts, provider.ModeChatCompletions, "priority")
	extra["model"] = "model-a"
	if got := facts.AskedTier(extra); got != "priority" {
		t.Fatalf("Facts.AskedTier = %q, want priority", got)
	}
	left := facts.WithoutTier(extra)
	headers, _ := left["extra_headers"].(map[string]any)
	if _, kept := left["routing"]; kept || len(headers) != 0 || left["model"] != "model-a" {
		t.Fatalf("Facts.WithoutTier did not strip mode fields cleanly: %v", left)
	}
}

// TestTierPrice checks tier pricing resolution from listed mode prices and TierShares multipliers.
func TestTierPrice(t *testing.T) {
	standard := provider.Price{Input: "2.00", Output: "10", CacheRead: "0.20", Threshold: 1000, Above: &provider.Price{Input: "4", Output: "20"}}
	facts := provider.Facts{ID: "model-a", Price: &standard, Modes: map[string]provider.Mode{
		"priority": {Body: map[string]any{"service_tier": "priority"}, Price: &provider.Price{Input: "5", Output: "25"}},
	}}
	if price, ok := facts.TierPrice("priority", nil); !ok || price.Input != "5" || price.Output != "25" {
		t.Fatalf("listed TierPrice = %+v (%v)", price, ok)
	}
	price, ok := facts.TierPrice("flex", map[string]string{"flex": "0.5"})
	if !ok || price.Input != "1" || price.Output != "5" || price.CacheRead != "0.1" || price.Above == nil || price.Above.Input != "2" {
		t.Fatalf("scaled flex TierPrice = %+v (%v)", price, ok)
	}
	if _, ok := facts.TierPrice("ultrafast", map[string]string{"flex": "0.5"}); ok {
		t.Fatal("expected false for tier without price or share")
	}
	if _, ok := (provider.Facts{ID: "model-b"}).TierPrice("flex", map[string]string{"flex": "0.5"}); ok {
		t.Fatal("expected false when standard price is nil")
	}
}
