package provider

import (
	"cmp"
	"path/filepath"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials/aws"
	bedrockconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// route selects the Bedrock API mode and endpoint URL for a request.
func route(r provider.Route, settings config.View) provider.Route {
	if configured := settings.GetString(providerconfig.APIMode); provider.KnownMode(configured) {
		if r.Mode = provider.APIMode(configured); r.Mode == provider.ModeCodexResponses {
			r = responses(r, settings)
		}
		return r
	}
	switch {
	case r.Mode == provider.ModeCodexResponses:
		r = responses(r, settings)
	case r.Mode == provider.ModeAnthropicMessages && r.Auth == provider.AuthAWSSigV4:
	default:
		r.Mode = provider.ModeBedrockConverse
	}
	return r
}

// responses routes Codex Responses requests to Mantle on standard endpoints, or /openai/v1 on FIPS or custom endpoints.
func responses(r provider.Route, settings config.View) provider.Route {
	region, variant, published := aws.BedrockRuntime.Owns(r.BaseURL)
	if strings.TrimSpace(r.BaseURL) == "" || published && !variant.FIPS {
		r.Region = cmp.Or(r.Region, region, aws.EndpointRegion(r.BaseURL), "us-east-1")
		r.BaseURL = aws.MantleURL(r.Region)
		if path := mantlePath(settings.Config(), r.Region, r.Model); path != "" {
			r.BaseURL = MantleHost(r.Region) + path
		}
		return r
	}
	r.Region = cmp.Or(r.Region, region, aws.EndpointRegion(r.BaseURL))
	if !strings.HasSuffix(strings.TrimRight(r.BaseURL, "/"), "/openai/v1") {
		r.BaseURL = strings.TrimRight(r.BaseURL, "/") + "/openai/v1"
	}
	return r
}

// MantleHost returns the Bedrock Mantle base host URL for region.
func MantleHost(region string) string {
	return strings.TrimSuffix(strings.TrimRight(aws.MantleURL(region), "/"), "/openai/v1")
}

// mantleCache is the cache filename storing per-region Mantle model paths.
const mantleCache = "bedrock_mantle_paths.json"

// mantleLock serializes writes to the Mantle paths cache file.
var mantleLock sync.Mutex

// SaveMantlePaths persists the Mantle API path mapping for region in the profile cache.
func SaveMantlePaths(cfg *config.Config, region string, paths map[string]string) {
	mantleLock.Lock()
	defer mantleLock.Unlock()
	err := fsx.UpdateJSON(filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", mantleCache), 0o600, func(all *map[string]map[string]string) error {
		if *all == nil {
			*all = map[string]map[string]string{}
		}
		(*all)[region] = paths
		return nil
	})
	if err != nil {
		log.Debug().Err(err).Str("region", region).Msg("Failed to save Bedrock Mantle paths")
	}
}

// mantlePath returns the cached Mantle API path for model in region, or "" if missing.
func mantlePath(cfg *config.Config, region, model string) string {
	if cfg == nil || model == "" {
		return ""
	}
	saved, _ := fsx.ReadJSON[map[string]map[string]string](filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", mantleCache))
	return saved[region][model]
}

// MantleListed reports whether Mantle serves models for the given runtime URL.
func MantleListed(runtime string) bool {
	_, variant, published := aws.BedrockRuntime.Owns(runtime)
	return strings.TrimSpace(runtime) == "" || published && !variant.FIPS
}

// configured builds the Bedrock guardrail config from provider settings, or returns nil if incomplete.
func configured(call *provider.Call) map[string]any {
	id, version := call.Settings.GetString(bedrockconfig.Guardrail), call.Settings.GetString(bedrockconfig.GuardrailVersion)
	if id == "" || version == "" {
		return nil
	}
	return map[string]any{"guardrailIdentifier": id, "guardrailVersion": version,
		"streamProcessingMode": call.Settings.GetString(bedrockconfig.GuardrailStreaming), "trace": call.Settings.GetString(bedrockconfig.GuardrailTrace)}
}

// guardrail attaches guardrailConfig to Converse request bodies.
func guardrail(call *provider.Call) (map[string]any, map[string]any) {
	if call.Route.Mode != provider.ModeBedrockConverse {
		return nil, nil
	}
	if g := configured(call); g != nil {
		return nil, map[string]any{"guardrailConfig": g}
	}
	return nil, nil
}

// guardrailHeaders adds Bedrock guardrail headers for Anthropic Messages InvokeModel requests.
func guardrailHeaders(call *provider.Call) map[string]string {
	g := configured(call)
	if call.Route.Mode != provider.ModeAnthropicMessages || g == nil {
		return nil
	}
	headers := map[string]string{"X-Amzn-Bedrock-GuardrailIdentifier": g["guardrailIdentifier"].(string),
		"X-Amzn-Bedrock-GuardrailVersion": g["guardrailVersion"].(string)}
	switch strings.ToLower(g["trace"].(string)) {
	case "enabled", "enabled_full", "true":
		headers["X-Amzn-Bedrock-Trace"] = "ENABLED"
	}
	return headers
}
