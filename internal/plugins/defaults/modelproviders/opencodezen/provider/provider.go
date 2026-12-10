package provider

import (
	"encoding/json"
	"net/http"
	"strings"

	opencodezenconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/opencodezen/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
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
		ReservedTools:      reserved,
		Shape:              shape,
		RequestHeaders:     session,
		KeyHeaders:         keyHeaders,
		DisplayName:        opencodezenconfig.ZenTitle,
		Description:        "Models picked by OpenCode for coding",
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
		KeyHeaders:        keyHeaders,
		DisplayName:       opencodezenconfig.GoTitle,
		Description:       "Open coding models, with your plan's key",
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

// attribution returns the attribution headers OpenCode's backends read, with icebath's user agent.
func attribution() map[string]string {
	headers := provider.Attribution()
	headers["User-Agent"] = provider.UserAgent("IcebathAgent")
	return headers
}

// What OpenCode Go says when the upstream of one model limited the request, as against its plan's own windows
const upstreamFailed = "upstream request failed"

// goRefusal reads a 429 from OpenCode Go that says the upstream request failed as one model's upstream limit: the session moves to its
// fallback and the key stays in place, since it still serves every other model. Any other refusal keeps the host's reading, so a spent plan
// window still benches the key
func goRefusal(failure *provider.APIError) {
	if failure.StatusCode != http.StatusTooManyRequests || !strings.Contains(refusalText(failure), upstreamFailed) {
		return
	}
	failure.Reason = provider.ReasonUpstreamRateLimit
	failure.Kind = failure.Reason.Kind()
	failure.Hints = provider.Hints{Retry: true, Fallback: true}
	failure.Rotate, failure.Fallback = new(false), new(true)
}

// refusalText returns the lower case text a refusal can be read by: its message, the error it came with and the whole reply body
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

// goCap returns the output cap of an OpenCode Go request: the one it asks, otherwise the most the model writes when a source states it,
// since the relay's own default is above what some models take. A model with no stated limit goes without a cap
func goCap(call *provider.Call, requested int) int {
	if requested > 0 {
		return requested
	}
	return call.Facts.MaxOutput
}
