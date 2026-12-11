package provider

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	customconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/custom/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// specs holds the registry whose declared endpoints pick a custom server's default request format.
type specs struct {
	registry *provider.Registry
}

func Register(registry *provider.Registry) {
	registry.Register(specs{registry: registry})
}

// Specs returns the provider specification for user-configured custom endpoints.
func (s specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:        customconfig.Name,
		Wording:     wording,
		Rank:        10,
		DisplayName: customconfig.Title,
		Description: "A self-hosted or rented model server",
		Mode:        provider.ModeChatCompletions,
		Auth:        provider.AuthNone,
		Local:       true,
		Settings: []config.Setting{
			{Key: customconfig.KeyEnv, Title: "Key variable", About: "Environment variable with the API key.",
				Help: "Used when the account has no saved API key.", Default: "", Advanced: true},
			{Key: providerconfig.CatalogProvider, Title: "Model details from", About: "Source for model limits and pricing.",
				Help: "A provider type or provider name in the models.dev registry.", Default: "", Advanced: true},
			{Key: customconfig.OllamaNumCtx, Title: "Ollama context size", About: "Context size sent to an Ollama server on each request.",
				Help: "Leave blank to use the server's default.", Default: 0, Empty: true, Least: config.Num(1), Counts: "tokens", Advanced: true},
		},
		Bound: []string{customconfig.KeyEnv},
		Billing: []provider.Billing{
			{Label: "Groq", URL: "https://console.groq.com/settings/billing", Hosts: []string{"api.groq.com"}},
			{Label: "Mistral", URL: "https://console.mistral.ai/billing", Hosts: []string{"api.mistral.ai"}},
			{Label: "Together AI", URL: "https://api.together.ai/settings/billing", Hosts: []string{"api.together.ai", "api.together.xyz"}},
			{Label: "Perplexity", URL: "https://www.perplexity.ai/settings/api", Hosts: []string{"perplexity.ai"}},
			{Label: "Cohere", URL: "https://dashboard.cohere.com/billing", Hosts: []string{"api.cohere.com", "api.cohere.ai"}},
		},
		Resolve: func(spec provider.Spec, settings config.View) provider.Spec {
			if !provider.KnownMode(settings.GetString(providerconfig.APIMode)) {
				spec.Mode = s.registry.Claim(spec.BaseURL).Mode
			}
			if httpx.BaseHostMatches(spec.BaseURL, "api.perplexity.ai") {
				spec.ReservedTools = perplexityReserved
			}
			if variable := settings.GetString(customconfig.KeyEnv); variable != "" {
				spec.KeyEnv = []string{variable}
			}
			spec.Carriers = carriers(spec.BaseURL)
			spec.ShortToolIDs = httpx.BaseHostMatches(spec.BaseURL, "mistral.ai")
			return spec
		},
		DefaultReasoning: defaultReasoning,
		Shape:            shape,
		Carriers:         carriers(""),
	}}
}

// wording declares the error text of servers people run themselves: the model length cap of vLLM and of hosts built on it, the memory
// guard of MLX servers, which refuses a prefill by its memory peak, and the budget and key refusals of LiteLLM proxies.
var wording = []provider.Wording{
	{Reason: provider.ReasonContextOverflow, Phrases: []string{"exceeds the max_model_len", "max_model_len", "must be less than max_seq_len"}},
	{Reason: provider.ReasonOverloaded, Phrases: []string{"memory guard", "memory_guard_tier", "dynamic ceiling", "prefill would require",
		"predicted peak" + " would", "prefill safety cap", "metal_cap"},
		Codes: []string{"prefill_memory_exceeded", "prefill_memory_aborted", "omlx_prefill_memory_exceeded"}},
	{Reason: provider.ReasonBilling, Phrases: []string{"hard billing limit"}, Codes: []string{"terminal_quota_exhausted"}},
	{Reason: provider.ReasonAuth, Phrases: []string{"no connected db", "no api key passed in"}},
}
