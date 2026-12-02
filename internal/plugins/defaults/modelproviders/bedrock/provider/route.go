package provider

import (
	"cmp"
	"regexp"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials/aws"
	bedrockconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

// OpenAI models Bedrock Mantle serves over the Responses API, by their bare in region ids
var MantleModels = []string{"openai.gpt-6-astra", "openai.gpt-6.1-sol", "openai.gpt-6-sol", "openai.gpt-6-luna", "openai.gpt-5.5", "openai.gpt-5.6-sol",
	"openai.gpt-5.6-terra", "openai.gpt-5.6-luna"}

// Claude on Bedrock in any regional or global profile form
var claudeModel = regexp.MustCompile(`(?i)^(?:(?:global|us|eu|apac|ap|au|jp|ca|sa|me|af)\.)?anthropic\.claude`)

// API and address a Bedrock request takes for its model: a bare OpenAI id goes to the Responses API, Claude signed with AWS to the
// Anthropic Messages API of the runtime, every other model to Converse; the API the provider is set to when it is set
func route(r provider.Route, settings config.View) provider.Route {
	if configured := settings.GetString(providerconfig.APIMode); provider.KnownMode(configured) {
		if r.Mode = provider.APIMode(configured); r.Mode == provider.ModeCodexResponses {
			r = responses(r)
		}
		return r
	}
	switch {
	case slices.Contains(MantleModels, strings.ToLower(strings.TrimSpace(r.Model))):
		r.Mode = provider.ModeCodexResponses
		r = responses(r)
	case claudeModel.MatchString(r.Model) && r.Auth == provider.AuthAWSSigV4:
		r.Mode = provider.ModeAnthropicMessages
	default:
		r.Mode = provider.ModeBedrockConverse
	}
	return r
}

// Address of the Responses API for the route: Mantle's in the region while the runtime is AWS's ordinary host there; the runtime's own
// /openai/v1, where Bedrock serves the same API, while the runtime is a FIPS host, which Mantle has none of, or an address the person
// configured, such as a VPC endpoint the requests must not leave
func responses(r provider.Route) provider.Route {
	region, variant, published := aws.BedrockRuntime.Owns(r.BaseURL)
	if strings.TrimSpace(r.BaseURL) == "" || published && !variant.FIPS {
		r.Region = cmp.Or(r.Region, region, aws.EndpointRegion(r.BaseURL), "us-east-1")
		r.BaseURL = aws.MantleURL(r.Region)
		return r
	}
	r.Region = cmp.Or(r.Region, region, aws.EndpointRegion(r.BaseURL))
	if !strings.HasSuffix(strings.TrimRight(r.BaseURL, "/"), "/openai/v1") {
		r.BaseURL = strings.TrimRight(r.BaseURL, "/") + "/openai/v1"
	}
	return r
}

// The provider's guardrail, nil unless its id and version are both set
func configured(call *provider.Call) map[string]any {
	id, version := call.Settings.GetString(bedrockconfig.Guardrail), call.Settings.GetString(bedrockconfig.GuardrailVersion)
	if id == "" || version == "" {
		return nil
	}
	return map[string]any{"guardrailIdentifier": id, "guardrailVersion": version,
		"streamProcessingMode": call.Settings.GetString(bedrockconfig.GuardrailStreaming), "trace": call.Settings.GetString(bedrockconfig.GuardrailTrace)}
}

// Guardrail of a Converse request, in its body
func guardrail(call *provider.Call) (map[string]any, map[string]any) {
	if call.Route.Mode != provider.ModeBedrockConverse {
		return nil, nil
	}
	if g := configured(call); g != nil {
		return nil, map[string]any{"guardrailConfig": g}
	}
	return nil, nil
}

// Guardrail of an InvokeModel request of the Anthropic Messages API, in its headers, the only place that API takes it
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
