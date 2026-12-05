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

// route returns a Bedrock request's API and address. The API set in the provider's settings comes first. Without that setting, the
// route keeps the API that the host chose from the model's listed facts: the Responses API at its own address, the runtime's Anthropic
// Messages API for a route signed with AWS (a Bedrock API key sends Converse instead), and Converse for every other API.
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

// responses returns the route at the Responses API's address. That is Mantle's address in the region while the runtime is AWS's
// ordinary host there, under the path that Mantle's listing gave for the model. It is the runtime's own /openai/v1 path while the runtime
// is a FIPS host, because Mantle has no FIPS host, or an address the user configured, such as a VPC endpoint that the requests must not
// leave.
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

// MantleHost returns Bedrock Mantle's host address in the region, without an API path.
func MantleHost(region string) string {
	return strings.TrimSuffix(strings.TrimRight(aws.MantleURL(region), "/"), "/openai/v1")
}

// mantleCache is the file in the profile's cache folder that saves, by region and then model id, the path that Bedrock Mantle's listing
// gave for each model.
const mantleCache = "bedrock_mantle_paths.json"

// mantleLock serializes the writes to every profile's Mantle path file.
var mantleLock sync.Mutex

// SaveMantlePaths saves the path that Bedrock Mantle's listing gave for each model in the region, by model id, in the profile's cache
// folder. A Mantle model's Responses API address ends in its path.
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
		log.Debug().Err(err).Str("region", region).Msg("A region's Bedrock Mantle paths could not be saved")
	}
}

// mantlePath returns the path that Bedrock Mantle's listing gave for the model in the region. It is empty when the profile's cache does
// not have a path for the model.
func mantlePath(cfg *config.Config, region, model string) string {
	if cfg == nil || model == "" {
		return ""
	}
	saved, _ := fsx.ReadJSON[map[string]map[string]string](filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", mantleCache))
	return saved[region][model]
}

// MantleListed reports whether Bedrock Mantle answers for the runtime address: the address is empty or AWS's ordinary runtime host, not a
// FIPS host and not an address the user configured.
func MantleListed(runtime string) bool {
	_, variant, published := aws.BedrockRuntime.Owns(runtime)
	return strings.TrimSpace(runtime) == "" || published && !variant.FIPS
}

// configured returns the provider's guardrail. It is nil unless its id and version are both set.
func configured(call *provider.Call) map[string]any {
	id, version := call.Settings.GetString(bedrockconfig.Guardrail), call.Settings.GetString(bedrockconfig.GuardrailVersion)
	if id == "" || version == "" {
		return nil
	}
	return map[string]any{"guardrailIdentifier": id, "guardrailVersion": version,
		"streamProcessingMode": call.Settings.GetString(bedrockconfig.GuardrailStreaming), "trace": call.Settings.GetString(bedrockconfig.GuardrailTrace)}
}

// guardrail puts the provider's guardrail in a Converse request's body.
func guardrail(call *provider.Call) (map[string]any, map[string]any) {
	if call.Route.Mode != provider.ModeBedrockConverse {
		return nil, nil
	}
	if g := configured(call); g != nil {
		return nil, map[string]any{"guardrailConfig": g}
	}
	return nil, nil
}

// guardrailHeaders puts the provider's guardrail in an Anthropic Messages InvokeModel request's headers, the only place where that API
// accepts it.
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
