package provider

import (
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials/aws"
	bedrockconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:               bedrockconfig.Name,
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
		TierShares:         tierShares,
		AutoTier:           transportconfig.CacheShort,
		Route:              route,
		RequestHeaders:     guardrailHeaders,
		Shape:              guardrail,
		Claims:             runtimeHost,
		MessagesPlatform:   provider.PlatformBedrock,
		Settings: []config.Setting{
			{Key: bedrockconfig.Region, Title: "AWS region", About: "AWS region for signing and sending requests.",
				Help: "Pick the region where your account has the models turned on. Leave empty to follow AWS_REGION, AWS_DEFAULT_REGION, " +
					"then the AWS profile.", Default: "", Empty: true, Options: regions},
			{Key: bedrockconfig.FIPS, Title: "FIPS hosts", About: "Send every AWS call to a FIPS 140 validated host.",
				Help: "Leave empty to follow AWS_USE_FIPS_ENDPOINT, then the AWS profile's use_fips_endpoint. A region without a FIPS " +
					"host is refused, never sent to another host.", Default: "", Empty: true, Advanced: true, Options: config.Options(
					config.Option{Value: "true", Title: "On", About: "Every call goes to a FIPS host"},
					config.Option{Value: "false", Title: "Off", About: "Every call goes to the ordinary hosts"})},
			{Key: bedrockconfig.DualStack, Title: "Dual-stack hosts", About: "Send every AWS call to a host that answers over IPv4 and IPv6.",
				Help: "Leave empty to follow AWS_USE_DUALSTACK_ENDPOINT, then the AWS profile's use_dualstack_endpoint. Bedrock has " +
					"no dual-stack host, so On refuses its calls.", Default: "", Empty: true, Advanced: true, Options: config.Options(
					config.Option{Value: "true", Title: "On", About: "Every call goes to a dual-stack host"},
					config.Option{Value: "false", Title: "Off", About: "Every call goes to the ordinary hosts"})},
			{Key: bedrockconfig.Guardrail, Title: "Guardrail ID", About: "Bedrock guardrail that checks replies.",
				Help: "Set the guardrail version as well.", Default: "", Advanced: true},
			{Key: bedrockconfig.GuardrailVersion, Title: "Guardrail version", About: "Version of the Guardrail ID.",
				Default: "", Advanced: true},
			{Key: bedrockconfig.GuardrailStreaming, Title: "Guardrail streaming", About: "When the guardrail checks a reply that streams in.",
				Default: "async", Advanced: true, Options: config.Options(
					config.Option{Value: "async", Title: "Async", About: "Check while the reply is shown"},
					config.Option{Value: "sync", Title: "Sync", About: "Check text before it is shown"})},
			{Key: bedrockconfig.GuardrailTrace, Title: "Guardrail trace", About: "Whether Bedrock reports why the guardrail acted.", Default: "disabled",
				Advanced: true, Options: config.Options(config.Option{Value: "disabled", Title: "Off", About: "No report"},
					config.Option{Value: "enabled", Title: "On", About: "Report why the guardrail acted"},
					config.Option{Value: "enabled_full", Title: "Full", About: "Report why the guardrail acted, in full detail"})},
		},
		// An account is a Bedrock key, an AWS credentials file, or a scanned AWS profile
		Account: []config.Setting{providerconfig.APIKey(),
			{Key: bedrockconfig.Profile, Title: "AWS profile", About: "AWS profile for signing Bedrock requests.",
				Help: "Leave empty to use AWS_PROFILE or the default profile.", Default: "", Empty: true,
				Custom: true, OptionsOf: profiles},
			bedrockconfig.KeyFile,
			{Key: bedrockconfig.Source, Title: "AWS source", About: "How this AWS account was connected.", Default: "", Internal: true}},
	}}
}

// runtimeHost reports whether the address is a host of Bedrock's runtime under an AWS domain: ordinary, FIPS or dual-stack in any
// partition and region, or a VPC endpoint of the runtime
func runtimeHost(address string) bool {
	host := httpx.BaseHost(address)
	labeled := slices.ContainsFunc(strings.Split(host, "."), func(label string) bool { return strings.HasPrefix(label, "bedrock-runtime") })
	return labeled && aws.Domain(host)
}
