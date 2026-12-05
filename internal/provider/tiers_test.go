package provider_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// The words of the tiers, and the tiers a request asks for with every request
func TestTierWords(t *testing.T) {
	if tier, err := provider.Tier("slow"); err != nil || tier != "flex" || !provider.StaticTier(tier) || provider.TierWord(tier) != "slow" {
		t.Fatalf("slow is the tier %q (%v), asked with every request %v, said as %q", tier, err, provider.StaticTier(tier),
			provider.TierWord(tier))
	}
	if tier, err := provider.Tier("fast"); err != nil || tier != "priority" || provider.TierWord(tier) != "fast" {
		t.Fatalf("fast is the tier %q (%v)", tier, err)
	}
	if _, err := provider.Tier("warp"); err == nil {
		t.Fatal("a word that names no tier was taken")
	}
	for name, want := range map[string]string{"fast": "priority", "priority": "priority", "ultrafast": "ultrafast", "flex": "flex", "slow": "flex",
		"pro": "", "auto": ""} {
		if got := provider.TierOfMode(name); got != want {
			t.Errorf("the mode %q stands for the tier %q, want %q", name, got, want)
		}
	}
}

// A tier a source lists is asked with the fields and headers the source gives. One no source lists is asked with the API's plain field,
// so the provider's answer or refusal says whether the model has it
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
		{"a listed fast mode with its header", listed, provider.ModeAnthropicMessages, "priority",
			map[string]any{"speed": "fast", "extra_headers": map[string]any{"x-mode": "fast-preview"}}},
		{"a listed flex mode", listed, provider.ModeChatCompletions, "flex", map[string]any{"service_tier": "flex"}},
		{"a tier the listing lacks, asked plainly", listed, provider.ModeChatCompletions, "ultrafast", map[string]any{"service_tier": "ultrafast"}},
		{"an unknown model on chat completions", unknown, provider.ModeChatCompletions, "flex", map[string]any{"service_tier": "flex"}},
		{"an unknown model on Responses", unknown, provider.ModeCodexResponses, "priority", map[string]any{"service_tier": "priority"}},
		{"an unknown model on Bedrock Converse", unknown, provider.ModeBedrockConverse, "flex",
			map[string]any{"serviceTier": map[string]any{"type": "flex"}}},
		{"an unknown model's fast mode on Anthropic Messages", unknown, provider.ModeAnthropicMessages, "priority", map[string]any{"speed": "fast"}},
		{"a program that runs its own turns", unknown, provider.ModeACP, "priority", nil},
		{"a tier no single request asks for", unknown, provider.ModeChatCompletions, "auto", nil},
	}
	for _, c := range cases {
		if got := provider.TierFields(c.facts, c.mode, c.tier); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	if got := listed.Tiers(); !reflect.DeepEqual(got, []string{"priority", "flex"}) {
		t.Errorf("the listed tiers are %v", got)
	}
}

// A tier the provider refused for the model is asked no more: a refusal kept for the tier, one of the field it is asked with, and one with
// room for it later that lasts until its time
func TestRefusedTiers(t *testing.T) {
	cases := []struct {
		name    string
		refused map[string]string
		want    bool
	}{
		{"the tier refused", map[string]string{provider.TierRefusal("flex"): provider.RemedyDrop}, true},
		{"its field dropped", map[string]string{"service_tier": provider.RemedyDrop}, true},
		{"its field taking other values", map[string]string{"service_tier": provider.OneOf("auto", "default")}, true},
		{"its field taking it", map[string]string{"service_tier": provider.OneOf("auto", "flex")}, false},
		{"no room until later", map[string]string{provider.TierRefusal("flex"): provider.Until(time.Now().Add(time.Hour))}, true},
		{"no room until a time that passed", map[string]string{provider.TierRefusal("flex"): provider.Until(time.Now().Add(-time.Hour))}, false},
		{"another tier refused", map[string]string{provider.TierRefusal("priority"): provider.RemedyDrop}, false},
	}
	for _, c := range cases {
		facts := provider.Facts{ID: "model-a", Refused: c.refused}
		if got := facts.TierRefused(provider.ModeChatCompletions, "flex"); got != c.want {
			t.Errorf("%s: refused %v, want %v", c.name, got, c.want)
		}
		if asked := provider.TierFields(facts, provider.ModeChatCompletions, "flex") != nil; asked == c.want {
			t.Errorf("%s: the tier is asked %v", c.name, asked)
		}
	}
}

// Every shape of a tier is read back as the tier it asks, and taken out whole, other fields kept: the plain fields, and the fields and
// headers a source lists for a mode
func TestTheShapesOfATier(t *testing.T) {
	shapes := map[string]map[string]any{
		"flex":      {"serviceTier": map[string]any{"type": "flex"}, "top_k": 3},
		"priority":  {"speed": "fast"},
		"ultrafast": {"service_tier": "ultrafast"},
	}
	for want, extra := range shapes {
		if got := provider.AskedTier(extra); got != want || !provider.NamesTier(extra) {
			t.Errorf("%v asks %q (named %v), want %q", extra, got, provider.NamesTier(extra), want)
		}
		if left := provider.WithoutTier(extra); provider.NamesTier(left) || provider.AskedTier(left) != "" {
			t.Errorf("%v keeps a tier: %v", extra, left)
		}
	}
	if provider.NamesTier(map[string]any{"top_k": 3}) {
		t.Error("fields that name no tier are said to")
	}
	facts := provider.Facts{ID: "model-a", Modes: map[string]provider.Mode{"fast": {Body: map[string]any{"routing": "quick"},
		Headers: map[string]string{"x-mode": "quick"}}}}
	extra := provider.TierFields(facts, provider.ModeChatCompletions, "priority")
	extra["model"] = "model-a"
	if got := facts.AskedTier(extra); got != "priority" {
		t.Fatalf("the listed fields ask %q", got)
	}
	left := facts.WithoutTier(extra)
	headers, _ := left["extra_headers"].(map[string]any)
	if _, kept := left["routing"]; kept || len(headers) != 0 || left["model"] != "model-a" {
		t.Fatalf("the listed tier is not taken out whole, or more is: %v", left)
	}
}

// A tier's price is the one a source lists with it, otherwise the model's price at the share the kind gives the tier
func TestTierPrice(t *testing.T) {
	standard := provider.Price{Input: "2.00", Output: "10", CacheRead: "0.20", Threshold: 1000, Above: &provider.Price{Input: "4", Output: "20"}}
	facts := provider.Facts{ID: "model-a", Price: &standard, Modes: map[string]provider.Mode{
		"priority": {Body: map[string]any{"service_tier": "priority"}, Price: &provider.Price{Input: "5", Output: "25"}},
	}}
	if price, ok := facts.TierPrice("priority", nil); !ok || price.Input != "5" || price.Output != "25" {
		t.Fatalf("the listed tier costs %+v (%v)", price, ok)
	}
	price, ok := facts.TierPrice("flex", map[string]string{"flex": "0.5"})
	if !ok || price.Input != "1" || price.Output != "5" || price.CacheRead != "0.1" || price.Above == nil || price.Above.Input != "2" {
		t.Fatalf("flex at half the price costs %+v (%v)", price, ok)
	}
	if _, ok := facts.TierPrice("ultrafast", map[string]string{"flex": "0.5"}); ok {
		t.Fatal("a tier with no listed price and no share has a price")
	}
	if _, ok := (provider.Facts{ID: "model-b"}).TierPrice("flex", map[string]string{"flex": "0.5"}); ok {
		t.Fatal("a model with no price has a price at a share")
	}
}
