package provider

import (
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	openaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

type specs struct{}

// endpoints declares the API host and its data-residency regions as Responses addresses, and the Codex backend as the sign-in backend.
var endpoints = []provider.Endpoint{{Domains: []string{openaiconfig.Host}, Mode: provider.ModeCodexResponses},
	{Match: openaiconfig.IsCodexBackend, SignIn: true}}

// Register registers the unified OpenAI provider spec.
func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	base := openaiconfig.BaseURL
	return []provider.Spec{{
		Name:               openaiconfig.Name,
		Wording:            wording,
		Rank:               2,
		SignIn:             true,
		DisplayName:        openaiconfig.Title,
		Description:        "OpenAI's models, with an API key or your ChatGPT plan",
		BaseURL:            base,
		BaseURLEnv:         openaiconfig.BaseURLEnv,
		ModelsURL:          provider.ModelsURL(base),
		Mode:               provider.ModeCodexResponses,
		Endpoints:          endpoints,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{openaiconfig.APIKeyEnv},
		Aliases:            []string{"openai-api", "openai-codex", "codex", "openai_codex", "chatgpt", "chatgpt-codex"},
		VisionToolMessages: true,
		ModelsDevID:        "openai",
		Encoding:           "o200k_base",
		ListPrices:         "openai.com",
		TierShares:         map[string]string{"flex": "0.5"},
		Billing: []provider.Billing{{
			Label: "OpenAI",
			URL:   "https://platform.openai.com/settings/organization/billing",
			Plan:  "https://chatgpt.com/#settings/Subscription",
		}},
		HeaderSources:          openaiconfig.Headers,
		ReservedTools:          []string{"tool_search"},
		AccountUsage:           accountUsage,
		ResetUsage:             resetUsage,
		RequestHeaders:         identity,
		Finish:                 finish,
		Adjust:                 adjust,
		Native:                 native,
		Route:                  routeHook,
		Resolve:                resolve,
		Classify:               refusal,
		Codes:                  map[string]provider.Reason{"server_error": provider.ReasonServerError},
		CapField:               capField,
		SupportsPromptCacheKey: true,
		ResponsesAllTurns:      true,
		ResponsesCounts:        true,
		Settings: []config.Setting{
			{Key: openaiconfig.Organization, Title: "Organization", About: "OpenAI organization billed for the requests.",
				Help: "Leave blank to use OPENAI_ORG_ID with api.openai.com. Find the ID in your OpenAI dashboard settings.", Default: ""},
			{Key: openaiconfig.Project, Title: "Project", About: "OpenAI project billed and limited for the requests.",
				Help: "Leave blank to use OPENAI_PROJECT_ID with api.openai.com. Setting this sends the project header to all addresses.", Default: ""},
			{Key: openaiconfig.LoginFlow, Title: "Sign-in method", About: "How you sign in to ChatGPT for Codex.", Default: openaiconfig.DeviceCode,
				Options: config.Options(config.Option{Value: openaiconfig.DeviceCode, Title: "Device code", About: "Enter a code on another device"},
					config.Option{Value: openaiconfig.Browser, Title: "Browser", About: "Sign in through a browser window on this computer"})},
			{Key: openaiconfig.Daybreak, Title: "Security research access", About: "Request Codex security research access in interactive sessions.",
				Help: "Applies only to interactive sessions on eligible Codex plans.", Default: false},
			{Key: openaiconfig.LargerWindow, Title: "Larger context window", About: "Use the expanded context window on supported models.",
				Help: "Compacts sessions later on supported models; other models keep their default window.", Default: false},
			{Key: openaiconfig.RefreshTimeout, Title: "Renewal time limit", About: "Time limit for a sign-in renewal.", Default: 20 * time.Second,
				Min: config.Bound(5 * time.Second), Env: []string{openaiconfig.RefreshTimeoutEnv}, Advanced: true},
		},
		Account: []config.Setting{
			providerconfig.APIKey(),
			{Key: openaiconfig.AccessToken, Title: "Access token", About: "Your ChatGPT sign-in token.", Default: "", Secret: true, Internal: true},
			{Key: openaiconfig.RefreshToken, Title: "Refresh token", About: "Token used to refresh the sign-in before expiration.", Default: "", Secret: true,
				Internal: true},
			{Key: openaiconfig.LastRefresh, Title: "Last renewed", About: "Timestamp of the last token refresh.", Default: "", Internal: true},
		},
	}}
}

func routeHook(route provider.Route, settings config.View) provider.Route {
	if route.Auth != provider.AuthOAuth {
		return route
	}
	base, custom := openaiconfig.OAuthBaseURL(route.BaseURL, route.Address, settings, settings.Getenv)
	route.BaseURL = base
	if !custom {
		route.Address = provider.Written{As: base, Read: base}
	}
	if route.Resolved != nil {
		resolved := *route.Resolved
		resolved.Included = true
		resolved.Auth = provider.AuthOAuth
		resolved.ResponsesIssuer = "codex_backend"
		resolved.ResponsesAllTurns, resolved.ResponsesCounts = false, false
		resolved.BaseURL = route.BaseURL
		resolved.ModelsURL = provider.ModelsURL(route.BaseURL)
		if len(resolved.HeaderSources) > 0 {
			filtered := make([]provider.HeaderSource, 0, len(resolved.HeaderSources))
			for _, source := range resolved.HeaderSources {
				if !source.APIKeyOnly {
					filtered = append(filtered, source)
				}
			}
			resolved.HeaderSources = filtered
		}
		route.Resolved = &resolved
	}
	return route
}

// capField is the output token limit field for OpenAI chat completions.
const capField = "max_completion_tokens"

// resolve restricts capField, SupportsPromptCacheKey, and Responses flags based on whether the base URL targets OpenAI.
func resolve(spec provider.Spec, _ config.View) provider.Spec {
	if !own(spec.BaseURL) {
		spec.CapField, spec.SupportsPromptCacheKey = "", false
	}
	if !openaiconfig.IsAPIHost(spec.BaseURL) && strings.TrimSpace(spec.BaseURL) != "" {
		spec.ResponsesAllTurns, spec.ResponsesCounts = false, false
	}
	return spec
}

// own reports whether address targets OpenAI's API (global or regional) or the ChatGPT Codex backend. Empty defaults to OpenAI.
func own(address string) bool {
	return strings.TrimSpace(address) == "" || openaiconfig.IsAPIHost(address) || openaiconfig.IsCodexBackend(address)
}

// fastTiers lists service tiers only available in OpenAI FastRegions.
var fastTiers = []string{"priority", "ultrafast"}

// native reports whether address is the Codex backend or an OpenAI data-residency region that supports fast service tiers.
func native(address string) bool {
	if openaiconfig.IsCodexBackend(address) {
		return true
	}
	region, ok := openaiconfig.Region(address)
	return ok && slices.Contains(openaiconfig.FastRegions, region)
}

// adjust applies the larger context window setting, rejects fast tiers in unsupported regions, and enables server-side compaction for OpenAI routes.
func adjust(route provider.Route, settings config.View, facts *provider.Facts) {
	if settings.GetBool(openaiconfig.LargerWindow) && facts.Largest > facts.Window {
		facts.Window = facts.Largest
	}
	if region, ok := openaiconfig.Region(route.BaseURL); ok && !slices.Contains(openaiconfig.FastRegions, region) {
		for _, tier := range fastTiers {
			facts.Refuse(provider.TierRefusal(tier), provider.RemedyDrop)
		}
	}
	// OpenAI's API and ChatGPT backend support server-side compaction unless a model rejects it.
	if facts.Compacts == provider.Unknown && (route.Auth == provider.AuthOAuth || own(route.BaseURL)) {
		facts.Compacts = provider.Yes
	}
}

// wording declares the error text OpenAI's servers send: Codex cyber-safety and moderation refusals, the ban relayed for a past policy
// violation, spend and usage cap codes, the ChatGPT-account model entitlement refusal, the image patch budget, a sign-in token without an
// account, and the code for an unsupported country.
var wording = []provider.Wording{
	{Reason: provider.ReasonContentPolicy, Phrases: []string{"flagged for possible cybersecurity risk", "trusted access for cyber",
		"violates our usage policies", "violates openai's usage policies"}},
	{Reason: provider.ReasonPolicyBlocked, Phrases: []string{"blocked for a previous policy violation"}},
	{Reason: provider.ReasonBilling, Codes: []string{"credit_balance_exhausted", "organization_spend_limit_exceeded",
		"organization_usage_limit_exceeded", "project_spend_limit_exceeded"}},
	{Reason: provider.ReasonEntitlement, Phrases: []string{"model is not supported when using codex with a chatgpt account"}},
	{Reason: provider.ReasonImageTooLarge, Phrases: []string{"patches after processing"}},
	{Reason: provider.ReasonAuth, Phrases: []string{"failed to extract accountid from token"}},
	{Reason: provider.ReasonRegionBlocked, Phrases: []string{"unsupported_country_region_territory"},
		Codes: []string{"unsupported_country_region_territory"}},
}
