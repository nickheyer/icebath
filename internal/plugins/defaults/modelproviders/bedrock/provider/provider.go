package provider

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	bedrockconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:               bedrockconfig.Name,
		DisplayName:        bedrockconfig.Title,
		Description:        "Claude and other models on AWS, with AWS credentials or a Bedrock key",
		BaseURL:            bedrockconfig.BaseURL,
		BaseURLEnv:         bedrockconfig.BaseURLEnv,
		Mode:               provider.ModeBedrockConverse,
		Auth:               provider.AuthAWSSigV4,
		Aliases:            []string{"aws", "aws-bedrock", "amazon-bedrock", "amazon"},
		DefaultModel:       bedrockconfig.DefaultModel,
		VisionToolMessages: true,
		StaticModels:       []string{"us.anthropic.claude-sonnet-5", "us.anthropic.claude-opus-5-5", "us.anthropic.claude-sonnet-4-6", "us.anthropic.claude-opus-4-6-v1", "us.anthropic.claude-haiku-4-5-20251001-v1:0", "us.anthropic.claude-sonnet-4-5-20250929-v1:0", "openai.gpt-6-astra", "openai.gpt-6.1-sol", "openai.gpt-6-sol", "openai.gpt-6-luna", "openai.gpt-5.5", "openai.gpt-5.6-sol", "openai.gpt-5.6-terra", "openai.gpt-5.6-luna", "us.amazon.nova-pro-v1:0", "us.amazon.nova-lite-v1:0", "us.amazon.nova-micro-v1:0", "deepseek.v3.2", "us.meta.llama4-maverick-17b-instruct-v1:0", "us.meta.llama4-scout-17b-instruct-v1:0"},
		ProbeAlways:        true,
		Prices:             prices,
		TierShares:         tierShares,
		DottedModels:       true,
		AutoLast:           true,
		Route:              route,
		RequestHeaders:     guardrailHeaders,
		Shape:              guardrail,
		Settings: []config.Setting{
			{Key: bedrockconfig.Region, Title: "AWS region", About: "Which AWS region requests are signed for and sent to.",
				Help: "Pick the region where your account has the models turned on.", Default: "", Options: regions},
			{Key: bedrockconfig.FIPS, Title: "FIPS hosts", About: "Whether every call to AWS goes to a host whose TLS is validated against FIPS 140.",
				Help: "From AWS settings follows AWS_USE_FIPS_ENDPOINT, then use_fips_endpoint of the AWS profile. A region with no FIPS host " +
					"is refused, never sent to another host.", Default: "", Advanced: true, Options: config.Options(
					config.Option{Title: "From AWS settings", About: "The AWS variable decides, else the AWS profile"},
					config.Option{Value: "true", Title: "On", About: "Every call goes to a FIPS host"},
					config.Option{Value: "false", Title: "Off", About: "Every call goes to the ordinary hosts"})},
			{Key: bedrockconfig.DualStack, Title: "Dual-stack hosts", About: "Whether every call to AWS goes to a host that answers over IPv4 and IPv6.",
				Help: "From AWS settings follows AWS_USE_DUALSTACK_ENDPOINT, then use_dualstack_endpoint of the AWS profile. AWS publishes " +
					"none for Bedrock itself, so On refuses its calls.", Default: "", Advanced: true, Options: config.Options(
					config.Option{Title: "From AWS settings", About: "The AWS variable decides, else the AWS profile"},
					config.Option{Value: "true", Title: "On", About: "Every call goes to a dual-stack host"},
					config.Option{Value: "false", Title: "Off", About: "Every call goes to the ordinary hosts"})},
			{Key: bedrockconfig.Guardrail, Title: "Guardrail ID", About: "The ID of the Bedrock guardrail that checks replies.",
				Help: "Set the guardrail version as well.", Default: "", Advanced: true},
			{Key: bedrockconfig.GuardrailVersion, Title: "Guardrail version", About: "The version of the Bedrock guardrail that checks replies.",
				Default: "", Advanced: true},
			{Key: bedrockconfig.GuardrailStreaming, Title: "Guardrail streaming", About: "When the guardrail checks a reply that streams in.",
				Default: "async", Advanced: true, Options: config.Options(
					config.Option{Value: "async", Title: "Without delay", About: "Check while the reply is shown"},
					config.Option{Value: "sync", Title: "Before showing", About: "Check text before it is shown"})},
			{Key: bedrockconfig.GuardrailTrace, Title: "Guardrail trace", About: "Whether Bedrock reports why the guardrail acted.", Default: "disabled",
				Advanced: true, Options: config.Options(config.Option{Value: "disabled", Title: "Off", About: "No report"},
					config.Option{Value: "enabled", Title: "On", About: "Report why the guardrail acted"},
					config.Option{Value: "enabled_full", Title: "Full", About: "Report why the guardrail acted, in full detail"})},
		},
		// An account is a Bedrock key or a profile of the AWS settings, so two AWS identities are two accounts of one provider
		Account: []config.Setting{providerconfig.APIKey(),
			{Key: bedrockconfig.Profile, Title: "AWS profile", About: "Which profile of your AWS settings this account signs in with.",
				Help: "The profiles are those of the AWS settings files the profile's environment names, ~/.aws/config and ~/.aws/credentials " +
					"when it names none.", Default: "", Custom: true, OptionsOf: profiles}},
	}}
}
