package provider

import (
	"encoding/json"
	"net/http"
	"strings"

	opencodezenconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/opencodezen/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	transportconfig "github.com/lotekrelay/icebath/v2/internal/transport/config"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	zenBase := opencodezenconfig.ZenBaseURL
	goBase := opencodezenconfig.GoBaseURL
	return []provider.Spec{{
		Name:               opencodezenconfig.ZenName,
		Wording:            wording,
		ReservedTools:      reserved,
		Shape:              shape,
		RequestHeaders:     session,
		KeyHeaders:         keyHeaders(),
		DisplayName:        opencodezenconfig.ZenTitle,
		Description:        "Curated coding models from OpenCode",
		BaseURL:            zenBase,
		BaseURLEnv:         opencodezenconfig.ZenBaseURLEnv,
		ModelsURL:          provider.ModelsURL(zenBase),
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{opencodezenconfig.ZenAPIKeyEnv},
		Aliases:            []string{"opencode", "opencode_zen", "zen"},
		Headers:            attribution(),
		Aggregator:         true,
		VisionToolMessages: true,
		CacheCeiling:       transportconfig.CacheShort,
		ModelsDevID:        "opencode",
	}, {
		Name:              opencodezenconfig.GoName,
		ReservedTools:     reserved,
		Shape:             shape,
		RequestHeaders:    session,
		Classify:          goRefusal,
		OutputCap:         goCap,
		KeyHeaders:        keyHeaders(),
		DisplayName:       opencodezenconfig.GoTitle,
		Description:       "Open coding models using your plan key",
		BaseURL:           goBase,
		BaseURLEnv:        opencodezenconfig.GoBaseURLEnv,
		ModelsURL:         provider.ModelsURL(goBase),
		Mode:              provider.ModeChatCompletions,
		Auth:              provider.AuthAPIKey,
		KeyEnv:            []string{opencodezenconfig.GoAPIKeyEnv},
		Aliases:           []string{"opencode_go", "go", "opencode-go-sub"},
		Headers:           attribution(),
		Aggregator:        true,
		RefuseToolImages:  true,
		ModelsDevID:       opencodezenconfig.GoName,
		MetadataHostnames: []string{"opencode.ai"},
		AccountUsage:      goUsage,
	}}
}

// attribution returns OpenCode attribution headers with icebath's User-Agent.
func attribution() map[string]string {
	headers := provider.Attribution()
	headers["User-Agent"] = provider.UserAgent("IcebathAgent")
	return headers
}

// Error substring returned by OpenCode Go when a model's upstream provider rate-limits a request.
const upstreamFailed = "upstream request failed"

// goRefusal classifies OpenCode Go 429 errors containing upstreamFailed as upstream model rate limits,
// triggering model fallback without rotating or disabling the plan key.
func goRefusal(failure *provider.APIError) {
	if failure.StatusCode != http.StatusTooManyRequests || !strings.Contains(refusalText(failure), upstreamFailed) {
		return
	}
	failure.Reason = provider.ReasonUpstreamRateLimit
	failure.Kind = failure.Reason.Kind()
	failure.Hints = provider.Hints{Retry: true, Fallback: true}
	failure.Rotate, failure.Fallback = new(false), new(true)
}

// refusalText joins the failure message, underlying error, and JSON body into lowercase text for matching.
func refusalText(failure *provider.APIError) string {
	parts := []string{failure.Message}
	if failure.Err != nil {
		parts = append(parts, failure.Err.Error())
	}
	if len(failure.Body) > 0 {
		if body, err := json.Marshal(failure.Body); err == nil {
			parts = append(parts, string(body))
		}
	}
	return strings.ToLower(strings.Join(parts, "\n"))
}

// goCap returns the requested max output tokens, falling back to the model's MaxOutput limit when unset.
func goCap(call *provider.Call, requested int) int {
	if requested > 0 {
		return requested
	}
	return call.Facts.MaxOutput
}

// wording declares the rejection of list content in tool messages the relays behind OpenCode Go send.
var wording = []provider.Wording{{Reason: provider.ReasonToolMedia, Phrases: []string{"tool_call.content must be string", "tool.content.str"}}}
