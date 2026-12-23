package provider

import (
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials/aws"
	bedrockconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	transportconfig "github.com/lotekrelay/icebath/v2/internal/transport/config"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// specs holds the cache of the foundation models application inference profiles stand for.
type specs struct {
	inference *inference
}

func Register(registry *provider.Registry) {
	registry.Register(specs{inference: &inference{}})
}

func (s specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:               bedrockconfig.Name,
		Wording:            wording,
		SignIn:             true,
		DisplayName:        bedrockconfig.Title,
		Description:        "Models on AWS, with AWS credentials or a Bedrock key",
		BaseURL:            bedrockconfig.BaseURL,
		BaseURLEnv:         bedrockconfig.BaseURLEnv,
		Mode:               provider.ModeBedrockConverse,
		Auth:               provider.AuthAWSSigV4,
		KeyEnv:             []string{bedrockconfig.APIKeyEnv},
		Aliases:            []string{"aws", "aws-bedrock", "amazon-bedrock", "amazon"},
		VisionToolMessages: true,
		ModelsDevID:        "amazon-bedrock",
		PriceSource:        priceSource,
		TierShares:         tierShares(),
		AutoTier:           transportconfig.CacheShort,
		Route:              route,
		Foundation:         s.inference.foundation,
		RequestHeaders:     guardrailHeaders,
		Shape:              guardrail,
		Claims:             runtimeHost,
		MessagesPlatform:   provider.PlatformBedrock,
		Settings: []config.Setting{
			{Key: bedrockconfig.Region, Title: "AWS region", About: "AWS region for signing and sending requests.",
				Help: "Pick the region where your account has models enabled. Leave empty to follow AWS_REGION, AWS_DEFAULT_REGION, " +
					"then the AWS profile.", Default: "", Empty: true, Options: regions},
			{Key: bedrockconfig.FIPS, Title: "FIPS hosts", About: "Send AWS calls to FIPS 140 validated hosts.",
				Help: "Leave empty to follow AWS_USE_FIPS_ENDPOINT, then the AWS profile's use_fips_endpoint. Regions without a FIPS " +
					"endpoint are rejected.", Default: "", Empty: true, Advanced: true, Options: config.Options(
					config.Option{Value: "true", Title: "On", About: "Route calls to FIPS hosts"},
					config.Option{Value: "false", Title: "Off", About: "Route calls to standard hosts"})},
			{Key: bedrockconfig.DualStack, Title: "Dual-stack hosts", About: "Send AWS calls to IPv4 and IPv6 hosts.",
				Help: "Leave empty to follow AWS_USE_DUALSTACK_ENDPOINT, then the AWS profile's use_dualstack_endpoint. Bedrock has " +
					"no dual-stack endpoint, so On rejects its calls.", Default: "", Empty: true, Advanced: true, Options: config.Options(
					config.Option{Value: "true", Title: "On", About: "Route calls to dual-stack hosts"},
					config.Option{Value: "false", Title: "Off", About: "Route calls to standard hosts"})},
			{Key: bedrockconfig.Guardrail, Title: "Guardrail ID", About: "Bedrock guardrail applied to responses.",
				Help: "Set the guardrail version as well.", Default: "", Advanced: true},
			{Key: bedrockconfig.GuardrailVersion, Title: "Guardrail version", About: "Version of the configured guardrail.",
				Default: "", Advanced: true},
			{Key: bedrockconfig.GuardrailStreaming, Title: "Guardrail streaming", About: "When the guardrail evaluates streamed responses.",
				Default: "async", Advanced: true, Options: config.Options(
					config.Option{Value: "async", Title: "Async", About: "Evaluate while streaming output"},
					config.Option{Value: "sync", Title: "Sync", About: "Evaluate text before showing output"})},
			{Key: bedrockconfig.GuardrailTrace, Title: "Guardrail trace", About: "Whether Bedrock includes guardrail trace data.", Default: "disabled",
				Advanced: true, Options: config.Options(config.Option{Value: "disabled", Title: "Off", About: "Disable trace output"},
					config.Option{Value: "enabled", Title: "On", About: "Include guardrail trace"},
					config.Option{Value: "enabled_full", Title: "Full", About: "Include full guardrail trace details"})},
		},
		// Account settings support a Bedrock API key, an AWS credentials file, or a scanned AWS profile.
		Account: []config.Setting{providerconfig.APIKey(),
			{Key: bedrockconfig.Profile, Title: "AWS profile", About: "AWS profile for signing Bedrock requests.",
				Help: "Leave empty to use AWS_PROFILE or the default profile.", Default: "", Empty: true,
				Custom: true, Domain: &config.Domain{
					Domain:  "providers",
					Service: providerv1connect.ProviderServiceName,
					RPCs:    []string{"List", "Connect", "RemoveAccount", "Status"},
					Label:   "Providers",
				}, OptionsOf: profiles},
			bedrockconfig.KeyFile,
			{Key: bedrockconfig.Source, Title: "AWS source", About: "How this AWS account was connected.", Default: "", Internal: true}},
	}}
}

// runtimeHost reports whether address is an AWS Bedrock runtime or VPC endpoint hostname.
func runtimeHost(address string) bool {
	host := httpx.BaseHost(address)
	labeled := slices.ContainsFunc(strings.Split(host, "."), func(label string) bool { return strings.HasPrefix(label, "bedrock-runtime") })
	return labeled && aws.Domain(host)
}

// wording declares the throttling exceptions AWS services send.
var wording = []provider.Wording{{Reason: provider.ReasonRateLimit, Phrases: []string{"throttlingexception", "servicequotaexceededexception"}}}
