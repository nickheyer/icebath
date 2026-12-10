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
		Description:        "Many companies' models behind one API key or OpenRouter sign-in",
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

// resolve gives one provider's refusals the hints that read its routing and its address
func resolve(spec provider.Spec, settings config.View) provider.Spec {
	spec.Classify = hinted(settings, spec.BaseURL)
	return spec
}

// The data use limit that asks the provider to keep nothing of the request
const zeroRetention = "zero_retention"

// requestBody returns the fields extraBody gives, with the routing the request's data use limits ask laid over the routing the settings
// give: no provider that collects data, and only providers that keep nothing when a limit asks that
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

// pinned returns what the request's data use limits ask, which every request of the call keeps whatever changes it on the way: the
// routing in its body, and its answer kept out of OpenRouter's response cache when a limit asks that nothing of it is kept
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

// dataPolicy returns the routing fields OpenRouter honours for the data use limits, nil for none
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

// keepsNothing reports whether a data use limit asks the provider to keep nothing of the request
func keepsNothing(limits []string) bool {
	return slices.ContainsFunc(limits, func(limit string) bool { return strings.EqualFold(strings.TrimSpace(limit), zeroRetention) })
}
