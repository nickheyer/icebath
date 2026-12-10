package provider

import (
	"cmp"
	"context"
	"maps"
	"math/big"
	"reflect"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Speed tier aliases and categories; normal tiers map to empty string.
var (
	normalTiers = map[string]bool{"": true, "normal": true, "default": true, "standard": true, "off": true, "none": true}
	tierWords   = map[string]string{"fast": "priority", "priority": "priority", "on": "priority", "ultrafast": "ultrafast", "ultra": "ultrafast",
		"auto": "auto", "cold": "cold", "slow": "flex", "flex": "flex"}
	// staticTiers lists per-request service tiers without time windows.
	staticTiers = map[string]bool{"priority": true, "ultrafast": true, "flex": true}
	// boundedTiers lists window-scoped fast tiers.
	boundedTiers = map[string]bool{"auto": true, "cold": true}
	// requestTiers defines canonical ordering for per-request tiers.
	requestTiers = []string{"priority", "ultrafast", "flex"}
)

// Tier parses a speed tier name, returning empty for normal or an error if unrecognized.
func Tier(word string) (string, error) {
	word = strings.ToLower(strings.TrimSpace(word))
	if normalTiers[word] {
		return "", nil
	}
	tier, ok := tierWords[word]
	if !ok {
		return "", &unknownTier{word}
	}
	return tier, nil
}

type unknownTier struct{ word string }

func (e *unknownTier) Error() string { return "Unknown service tier " + e.word + "." }

// StaticTier reports whether tier is a per-request tier (priority, ultrafast, or flex).
func StaticTier(tier string) bool { return staticTiers[tier] }

// BoundedTier reports whether tier is a window-scoped fast tier (auto or cold).
func BoundedTier(tier string) bool { return boundedTiers[tier] }

// TierWord returns the display name for tier.
func TierWord(tier string) string {
	switch tier {
	case "priority":
		return "fast"
	case "flex":
		return "slow"
	case "":
		return "normal"
	}
	return tier
}

// TierOfMode maps a Facts.Modes key to its canonical per-request tier, or empty if unsupported.
func TierOfMode(name string) string {
	if tier := tierWords[strings.ToLower(strings.TrimSpace(name))]; staticTiers[tier] {
		return tier
	}
	return ""
}

// TierMode returns the Mode matching tier in f.Modes, or false if unavailable.
func (f Facts) TierMode(tier string) (Mode, bool) {
	if mode, ok := f.Modes[tier]; ok {
		return mode, true
	}
	for _, name := range slices.Sorted(maps.Keys(f.Modes)) {
		if TierOfMode(name) == tier {
			return f.Modes[name], true
		}
	}
	return Mode{}, false
}

// FirstParty reports whether route targets the registered vendor API directly rather than a proxy or relay.
func (r *Registry) FirstParty(route Route) bool {
	if strings.TrimSpace(route.BaseURL) == "" {
		return true
	}
	registered, _ := r.Spec(route.Spec)
	switch {
	case httpx.SameBaseOrigin(route.BaseURL, registered.BaseURL):
		return true
	case registered.Own() || registered.Native == nil:
		return false
	}
	return registered.Native(route.BaseURL)
}

// Relayed returns a copy of f with first-party Modes cleared so relayed routes fall back to standard tier fields and learned refusals.
func (f Facts) Relayed() Facts {
	f.Modes = nil
	return f
}

// Tiers returns supported per-request tiers in canonical order (priority, ultrafast, flex).
func (f Facts) Tiers() []string {
	var tiers []string
	for _, tier := range requestTiers {
		if _, ok := f.TierMode(tier); ok {
			tiers = append(tiers, tier)
		}
	}
	return tiers
}

// TierFields returns request body fields (and extra_headers) to request tier on mode, or nil if unsupported or refused.
func TierFields(facts Facts, mode APIMode, tier string) map[string]any {
	if !staticTiers[tier] || facts.TierRefused(mode, tier) {
		return nil
	}
	return tierBody(facts, mode, tier)
}

// TierRefused reports whether tier or any of its request fields has an active refusal in f.Refused.
func (f Facts) TierRefused(mode APIMode, tier string) bool {
	if _, ok := f.Remedy(TierRefusal(tier)); ok {
		return true
	}
	asked := tierBody(f, mode, tier)
	if asked == nil {
		return false
	}
	remedied, _ := clone(asked).(map[string]any)
	return !reflect.DeepEqual(f.ApplyRefused(remedied), asked)
}

// tierBody returns request fields for tier from f.Modes or API defaults, ignoring refusals.
func tierBody(facts Facts, mode APIMode, tier string) map[string]any {
	if listed, ok := facts.TierMode(tier); ok && len(listed.Body) > 0 {
		body, _ := clone(listed.Body).(map[string]any)
		if len(listed.Headers) > 0 {
			headers := map[string]any{}
			for name, value := range listed.Headers {
				headers[name] = value
			}
			body["extra_headers"] = headers
		}
		return body
	}
	switch {
	case mode == ModeACP:
		return nil
	case mode == ModeBedrockConverse:
		return map[string]any{"serviceTier": map[string]any{"type": tier}}
	case mode == ModeAnthropicMessages && tier == "priority":
		return map[string]any{"speed": "fast"}
	}
	return map[string]any{"service_tier": tier}
}

// tierKeys lists standard request body keys that select a service tier.
var tierKeys = []string{"service_tier", "speed", "serviceTier"}

// NamesTier reports whether extra contains any standard service tier field.
func NamesTier(extra map[string]any) bool {
	for _, key := range tierKeys {
		if _, ok := extra[key]; ok {
			return true
		}
	}
	return false
}

// AskedTier extracts the canonical tier from standard request fields, or returns empty if none is set.
func AskedTier(extra map[string]any) string {
	if speed, _ := extra["speed"].(string); speed != "" {
		if tier := TierOfMode(speed); tier != "" {
			return tier
		}
	}
	if tier, _ := extra["service_tier"].(string); TierOfMode(tier) != "" {
		return TierOfMode(tier)
	}
	if shape, _ := extra["serviceTier"].(map[string]any); shape != nil {
		if tier, _ := shape["type"].(string); TierOfMode(tier) != "" {
			return TierOfMode(tier)
		}
	}
	return ""
}

// AskedTier extracts the canonical tier requested in extra using f.Modes first, then standard tier fields.
func (f Facts) AskedTier(extra map[string]any) string {
	for _, name := range slices.Sorted(maps.Keys(f.Modes)) {
		tier, body := TierOfMode(name), f.Modes[name].Body
		if tier == "" || len(body) == 0 {
			continue
		}
		carried := true
		for key, value := range body {
			if held, ok := extra[key]; !ok || !reflect.DeepEqual(held, value) {
				carried = false
				break
			}
		}
		if carried {
			return tier
		}
	}
	return AskedTier(extra)
}

// WithoutTier returns a copy of extra with standard service tier fields removed.
func WithoutTier(extra map[string]any) map[string]any {
	out := maps.Clone(extra)
	for _, key := range tierKeys {
		delete(out, key)
	}
	return out
}

// WithoutTier returns a copy of extra with both standard tier fields and model-specific f.Modes fields/headers removed.
func (f Facts) WithoutTier(extra map[string]any) map[string]any {
	out := WithoutTier(extra)
	for _, mode := range f.Modes {
		for key, value := range mode.Body {
			if held, ok := out[key]; ok && reflect.DeepEqual(held, value) {
				delete(out, key)
			}
		}
		if len(mode.Headers) == 0 {
			continue
		}
		switch headers := out["extra_headers"].(type) {
		case map[string]any:
			left := maps.Clone(headers)
			for name := range mode.Headers {
				delete(left, name)
			}
			out["extra_headers"] = left
		case map[string]string:
			left := maps.Clone(headers)
			for name := range mode.Headers {
				delete(left, name)
			}
			out["extra_headers"] = left
		}
	}
	return out
}

// TierPrice returns per-million-token pricing for tier from f.Modes or by scaling f.Price with shares[tier].
func (f Facts) TierPrice(tier string, shares map[string]string) (Price, bool) {
	if mode, ok := f.TierMode(tier); ok && mode.Price != nil {
		return *mode.Price, true
	}
	if f.Price == nil {
		return Price{}, false
	}
	share, ok := shares[tier]
	if !ok {
		return Price{}, false
	}
	return f.Price.Scaled(share)
}

// Scaled multiplies all price fields in p by decimal multiplier share, or returns false if share is not a valid number.
func (p Price) Scaled(share string) (Price, bool) {
	factor, ok := new(big.Rat).SetString(strings.TrimSpace(share))
	if !ok {
		return Price{}, false
	}
	scale := func(amount string) string {
		value, ok := new(big.Rat).SetString(strings.TrimSpace(amount))
		if !ok {
			return amount
		}
		text := value.Mul(value, factor).FloatString(6)
		text = strings.TrimRight(strings.TrimRight(text, "0"), ".")
		return cmp.Or(text, "0")
	}
	out := p
	out.Input, out.Output, out.CacheRead, out.CacheWrite, out.CacheWriteLong, out.Request = scale(p.Input), scale(p.Output),
		scale(p.CacheRead), scale(p.CacheWrite), scale(p.CacheWriteLong), scale(p.Request)
	if p.Above != nil {
		above, _ := p.Above.Scaled(share)
		out.Above = &above
	}
	if p.Then != nil {
		then, _ := p.Then.Scaled(share)
		out.Then = &then
	}
	return out, true
}

// Knower provides model defaults and resolved metadata facts (implemented by *models.Models).
type Knower interface {
	DefaultModel(cfg *config.Config, instance Instance) string
	Facts(ctx context.Context, cfg *config.Config, route Route) Facts
}

// Untiered reports whether the requested speed tier (word) is unsupported or refused on the target route, returning the resolved model and provider label.
func (r *Registry) Untiered(ctx context.Context, cfg *config.Config, known Knower, name, model, word string) (string, string, bool) {
	tier, err := Tier(word)
	if err != nil || !StaticTier(tier) {
		return "", "", false
	}
	name, model = strings.TrimSpace(name), strings.TrimSpace(model)
	if providerKey, modelKey, ok := r.Primary(); ok && name == "" {
		name = strings.TrimSpace(cfg.GetString(providerKey))
		model = cmp.Or(model, strings.TrimSpace(cfg.GetString(modelKey)))
	}
	instance, ok := r.Instance(cfg, name)
	if !ok {
		return "", "", false
	}
	model = cmp.Or(model, known.DefaultModel(cfg, instance))
	if model == "" {
		return "", "", false
	}
	spec := instance.Spec
	route := Route{Provider: instance.ID, Spec: spec.Name, Model: model, BaseURL: spec.BaseURL, Address: instance.Address, Mode: spec.Mode,
		Auth: spec.Auth, KeyHeader: spec.KeyHeader, Local: spec.Local, Resolved: &spec}
	if TierFields(known.Facts(ctx, cfg, route), spec.Mode, tier) != nil {
		return "", "", false
	}
	return model, instance.Label(), true
}
