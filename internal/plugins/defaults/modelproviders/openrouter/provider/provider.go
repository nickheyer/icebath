package provider

import (
	"maps"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	openrouterconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openrouter/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:               openrouterconfig.Name,
		Wording:            wording,
		Rank:               4,
		Settings:           settings(),
		ExtraBody:          requestBody,
		Pinned:             pinned,
		Shape:              shape,
		RequestHeaders:     headers,
		DefaultReasoning:   defaultReasoning,
		Classify:           hinted(config.View{}, openrouterconfig.BaseURL),
		Resolve:            resolve,
		Carriers:           []string{"reasoning_content", "reasoning", "reasoning_details"},
		DisplayName:        openrouterconfig.Title,
		Description:        "Models from multiple providers behind one API key or OpenRouter sign-in",
		SignupURL:          "https://openrouter.ai/keys",
		BaseURL:            openrouterconfig.BaseURL,
		BaseURLEnv:         openrouterconfig.BaseURLEnv,
		ModelsURL:          openrouterconfig.ModelsURL,
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{openrouterconfig.APIKeyEnv},
		Aliases:            []string{"or", "open-router"},
		Headers:            map[string]string{"HTTP-Referer": "https://github.com/nickheyer/icebath", "X-Title": "Icebath Agent"},
		Aggregator:         true,
		VisionToolMessages: true,
		ForwardMaxTokens:   true,
		SkipEmptyRetry:     true,
		CacheHeader:        "X-OpenRouter-Cache-Status",
		ResponseCacheOff:   map[string]string{cacheHeader: "false"},
		CatalogMarkers:     true,
		ModelsDevID:        openrouterconfig.Name,
		Billing:            []provider.Billing{{Label: "OpenRouter", URL: creditsURL}},
		AccountUsage:       accountUsage,
	}}
}

// resolve binds the OpenRouter error classifier to the resolved settings and base URL.
func resolve(spec provider.Spec, settings config.View) provider.Spec {
	spec.Classify = hinted(settings, spec.BaseURL)
	return spec
}

// zeroRetention requests zero data retention from upstream providers.
const zeroRetention = "zero_retention"

// requestBody merges extraBody with provider routing constraints required by DataUse limits.
func requestBody(call *provider.Call) map[string]any {
	fields := extraBody(call)
	policy := dataPolicy(call.DataUse)
	if len(policy) == 0 {
		return fields
	}
	routing := map[string]any{}
	if prefs, ok := fields["provider"].(map[string]any); ok {
		maps.Copy(routing, prefs)
	}
	maps.Copy(routing, policy)
	fields["provider"] = routing
	return fields
}

// pinned returns body and header overrides enforced across middleware for DataUse limits.
func pinned(call *provider.Call) map[string]any {
	policy := dataPolicy(call.DataUse)
	if len(policy) == 0 {
		return nil
	}
	fields := map[string]any{"provider": policy}
	if keepsNothing(call.DataUse) {
		fields["extra_headers"] = map[string]string{cacheHeader: "false"}
	}
	return fields
}

// dataPolicy returns OpenRouter provider routing constraints for DataUse limits, or nil if none apply.
func dataPolicy(limits []string) map[string]any {
	if !slices.ContainsFunc(limits, func(limit string) bool { return strings.TrimSpace(limit) != "" }) {
		return nil
	}
	policy := map[string]any{"data_collection": "deny"}
	if keepsNothing(limits) {
		policy["zdr"] = true
	}
	return policy
}

// keepsNothing reports whether limits include zero_retention.
func keepsNothing(limits []string) bool {
	return slices.ContainsFunc(limits, func(limit string) bool { return strings.EqualFold(strings.TrimSpace(limit), zeroRetention) })
}

// wording declares the error text OpenRouter sends: its organization budget cap and credit-limited output, the guardrail and data policy
// refusals that leave no endpoint, its prompt-injection guardrail, and a model with no endpoint serving tools.
var wording = []provider.Wording{
	{Reason: provider.ReasonBilling, Phrases: []string{"budget limit exceeded", "can only afford"}},
	{Reason: provider.ReasonPolicyBlocked, Phrases: []string{"no endpoints available matching your guardrail",
		"no endpoints available matching your data policy", "no endpoints found matching your data policy"}},
	{Reason: provider.ReasonGuardrail, Phrases: []string{"prompt injection patterns detected"}},
	{Reason: provider.ReasonModelNotFound, Phrases: []string{"no endpoints found that support tool use"}},
}
