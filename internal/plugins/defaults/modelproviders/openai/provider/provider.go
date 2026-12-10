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

// Register registers the unified OpenAI provider spec.
func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	base := openaiconfig.BaseURL
	return []provider.Spec{{
		Name:               openaiconfig.Name,
		Rank:               2,
		SignIn:             true,
		DisplayName:        openaiconfig.Title,
		Description:        "OpenAI's models, with an API key or your ChatGPT plan",
		BaseURL:            base,
		BaseURLEnv:         openaiconfig.BaseURLEnv,
		ModelsURL:          provider.ModelsURL(base),
		Mode:               provider.ModeCodexResponses,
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
				Help: "Leave empty to use OPENAI_ORG_ID with OpenAI's own address. The ID is in your OpenAI dashboard settings.", Default: ""},
			{Key: openaiconfig.Project, Title: "Project", About: "OpenAI project billed and limited for the requests.",
				Help: "Leave empty to use OPENAI_PROJECT_ID with OpenAI's own address. A project set here is sent to every address " +
					"this provider uses.", Default: ""},
			{Key: openaiconfig.LoginFlow, Title: "Sign-in method", About: "How you sign in to ChatGPT for Codex.", Default: openaiconfig.DeviceCode,
				Options: config.Options(config.Option{Value: openaiconfig.DeviceCode, Title: "Device code", About: "Enter a code on another device"},
					config.Option{Value: openaiconfig.Browser, Title: "Browser", About: "Sign in through a browser window on this computer"})},
			{Key: openaiconfig.Daybreak, Title: "Security research access", About: "Ask Codex for security research access in your own sessions.",
				Help: "Only sessions in your own terminal ask, and only on a Codex plan that offers this access.", Default: false},
			{Key: openaiconfig.LargerWindow, Title: "Larger context window", About: "Use the larger context window on models that offer a larger window.",
				Help: "Sessions on those models are summarized later. Other models keep their usual window.", Default: false},
			{Key: openaiconfig.RefreshTimeout, Title: "Renewal time limit", About: "Time limit for a sign-in renewal.", Default: 20 * time.Second,
				Min: config.Bound(5 * time.Second), Env: []string{openaiconfig.RefreshTimeoutEnv}, Advanced: true},
		},
		Account: []config.Setting{
			providerconfig.APIKey(),
			{Key: openaiconfig.AccessToken, Title: "Access token", About: "Your ChatGPT sign-in token.", Default: "", Secret: true, Internal: true},
			{Key: openaiconfig.RefreshToken, Title: "Refresh token", About: "Your token that renews the sign-in before it expires.", Default: "", Secret: true,
				Internal: true},
			{Key: openaiconfig.LastRefresh, Title: "Last renewed", About: "When the sign-in tokens were last renewed.", Default: "", Internal: true},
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

// Field OpenAI's chat completions API reads the output cap from for every model
const capField = "max_completion_tokens"

// resolve keeps the cap field and the prompt cache key, which OpenAI's own API takes, to a provider at OpenAI's address
func resolve(spec provider.Spec, _ config.View) provider.Spec {
	if !own(spec.BaseURL) {
		spec.CapField, spec.SupportsPromptCacheKey = "", false
	}
	if !openaiconfig.IsAPIHost(spec.BaseURL) && strings.TrimSpace(spec.BaseURL) != "" {
		spec.ResponsesAllTurns, spec.ResponsesCounts = false, false
	}
	return spec
}

// own reports an address of OpenAI's own: its API at the global host or a data-residency region, or the ChatGPT backend. An empty address
// is the kind's own
func own(address string) bool {
	return strings.TrimSpace(address) == "" || openaiconfig.IsAPIHost(address) || provider.OfficialCodex(address)
}

// fastTiers are the service tiers OpenAI serves only in its FastRegions
var fastTiers = []string{"priority", "ultrafast"}

// native reports whether an address is OpenAI's own API away from its global host: its Codex backend, or the host of a data-residency
// region that serves the fast tiers, where they are asked as on the global host
func native(address string) bool {
	if provider.OfficialCodex(address) {
		return true
	}
	region, ok := openaiconfig.Region(address)
	return ok && slices.Contains(openaiconfig.FastRegions, region)
}

// adjust gives the larger window the setting asks for, and on an address in a region with no fast tier reads both fast tiers as refused
// for every model, so the speed command, the speed doctor and the fast model offers all see that the route has none
func adjust(route provider.Route, settings config.View, facts *provider.Facts) {
	if settings.GetBool(openaiconfig.LargerWindow) && facts.Largest > facts.Window {
		facts.Window = facts.Largest
	}
	if region, ok := openaiconfig.Region(route.BaseURL); ok && !slices.Contains(openaiconfig.FastRegions, region) {
		for _, tier := range fastTiers {
			facts.Refuse(provider.TierRefusal(tier), provider.RemedyDrop)
		}
	}
	// OpenAI's own API and the ChatGPT backend compact a session themselves, until a refusal teaches otherwise for the model
	if facts.Compacts == provider.Unknown && (route.Auth == provider.AuthOAuth || own(route.BaseURL)) {
		facts.Compacts = provider.Yes
	}
}
