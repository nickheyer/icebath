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

// Speed tiers a request can ask for, as their words and the tiers they stand for: normal is none
var (
	normalTiers = map[string]bool{"": true, "normal": true, "default": true, "standard": true, "off": true, "none": true}
	tierWords   = map[string]string{"fast": "priority", "priority": "priority", "on": "priority", "ultrafast": "ultrafast", "ultra": "ultrafast",
		"auto": "auto", "cold": "cold", "slow": "flex", "flex": "flex"}
	// staticTiers lists the tiers that a request asks for directly, without their own window.
	staticTiers = map[string]bool{"priority": true, "ultrafast": true, "flex": true}
	// Tiers that ask for the fast one for a while: after each message a user sends, and on a session's first reply alone
	boundedTiers = map[string]bool{"auto": true, "cold": true}
	// Tiers a request asks for, in the order every list of them takes
	requestTiers = []string{"priority", "ultrafast", "flex"}
)

// Tier a word asks for, empty for the normal tier. An error for a word that names none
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

func (e *unknownTier) Error() string { return "There is no service tier named " + e.word + "." }

// Whether the tier is one a single request asks for: priority, ultrafast or flex
func StaticTier(tier string) bool { return staticTiers[tier] }

// Whether the tier asks for the fast one for a while rather than with every request, auto or cold
func BoundedTier(tier string) bool { return boundedTiers[tier] }

// Word a tier is shown by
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

// TierOfMode returns the tier a request asks for that a speed or service mode of Facts.Modes stands for, by the mode's name: priority for
// fast or priority, ultrafast, flex for flex or slow. Empty for a mode that is no tier a request asks for.
func TierOfMode(name string) string {
	if tier := tierWords[strings.ToLower(strings.TrimSpace(name))]; staticTiers[tier] {
		return tier
	}
	return ""
}

// TierMode returns the mode that a source lists for the tier: the one named as the tier first, then one whose name stands for it. ok is
// false when no source lists the tier for the model.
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

// FirstParty reports whether the route goes to its kind's own API, the one the speed and service modes that models.dev states for the
// kind's models describe. With the kind as its plugin registers it, that is a route with no address of its own, one at the origin of the
// address the kind registers, and for a kind whose address is not the user's to give, one at an address its Native names. A route anywhere
// else, such as a proxy, a relay of the kind's API or another host below the kind's own, takes the facts Relayed gives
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

// Relayed returns the facts that models.dev states for a model as they hold on a route that is not first party: without the speed and
// service modes, which describe the vendor's own API, so TierMode and Tiers list none and TierFields asks a tier with the API's plain
// fields, which the provider's refusal then teaches about
func (f Facts) Relayed() Facts {
	f.Modes = nil
	return f
}

// Tiers returns the tiers that a source lists for the model, in the order priority, ultrafast, flex.
func (f Facts) Tiers() []string {
	var tiers []string
	for _, tier := range requestTiers {
		if _, ok := f.TierMode(tier); ok {
			tiers = append(tiers, tier)
		}
	}
	return tiers
}

// TierFields returns the request fields that ask for the tier for the model over the API, with the headers the tier needs under
// extra_headers: the fields and headers a source lists for the tier, otherwise the API's plain field for it, so the provider's answer or
// refusal says whether the model has the tier. nil for a tier no single request asks for, for an API that takes no tier, and once the
// provider refused the tier for the model.
func TierFields(facts Facts, mode APIMode, tier string) map[string]any {
	if !staticTiers[tier] || facts.TierRefused(mode, tier) {
		return nil
	}
	return tierBody(facts, mode, tier)
}

// TierRefused reports whether the provider refused the tier for the model: a refusal kept for the tier itself while it holds, or one of a
// field the tier is asked with that changes what the tier's fields ask.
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

// tierBody returns the fields that ask for the tier, those a source lists or the API's plain ones, refusals aside.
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

// Fields of a request that name a tier in the shapes of the APIs' plain fields
var tierKeys = []string{"service_tier", "speed", "serviceTier"}

// Whether the request fields name a tier themselves, any tier, normal included
func NamesTier(extra map[string]any) bool {
	for _, key := range tierKeys {
		if _, ok := extra[key]; ok {
			return true
		}
	}
	return false
}

// AskedTier returns the tier the request fields ask for in the shapes of the APIs' plain fields: speed fast, service_tier, or serviceTier's
// type. Empty for none. Facts.AskedTier reads the fields a source lists for a tier too.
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

// AskedTier returns the tier the request fields ask for: the tier of a mode a source lists whose every field the request carries, otherwise
// the one the APIs' plain fields ask for. Empty for none.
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

// The request fields with every field that names a tier in the shapes of the APIs' plain fields taken out, so they ask for the usual one
func WithoutTier(extra map[string]any) map[string]any {
	out := maps.Clone(extra)
	for _, key := range tierKeys {
		delete(out, key)
	}
	return out
}

// WithoutTier returns the request fields with every field that names a tier taken out, so they ask for the usual one: the plain fields, and
// each field and header a source lists for a tier of the model.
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

// TierPrice returns what a million tokens cost at the tier: the price a source lists with the tier, otherwise the model's price taken at
// the share of the tier that the kind's TierShares give. ok is false when neither is known.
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

// Scaled returns the price with every amount taken at the share, a decimal such as 0.5 for half. ok is false for a share that is no number.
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

// Knower answers what the models host knows of models: the model a provider of the profile lands on when none is picked, and everything
// known about a route's model. *models.Models is one.
type Knower interface {
	DefaultModel(cfg *config.Config, instance Instance) string
	Facts(ctx context.Context, cfg *config.Config, route Route) Facts
}

// Untiered reports where the speed a place asks for (its Speed setting, by its word) has no tier on the route its requests take, which then
// go at the usual tier: the provider and the model the place names, otherwise the main ones of the profile, as Primary names their
// settings, the provider's default model for none. A tier has none once the provider refused it for the model. It returns the model and
// the provider's title for what is said of it. false for normal speed, a speed that asks for no tier with every request, a tier not
// refused, or a route that can't be told from the settings.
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
