package config

const (
	Name         = "bedrock"
	Title        = "AWS Bedrock"
	BaseURL      = "https://bedrock-runtime.us-east-1.amazonaws.com"
	DefaultModel = ""
)

const (
	APIKeyEnv  = "AWS_BEARER_TOKEN_BEDROCK"
	BaseURLEnv = "BEDROCK_BASE_URL"
	// Variable of the Anthropic Messages API's setting that sends Claude on Bedrock to an address of its own, over the runtime's
	ClaudeBaseURLEnv = "ANTHROPIC_BEDROCK_BASE_URL"
)

// Settings of a provider, below its name
const (
	// Region requests are signed for and sent to
	Region = "region"
	// Profile of the AWS shared config the provider signs in with
	Profile = "aws_profile"
	// Whether every call goes to AWS's FIPS hosts and to its dual-stack hosts, each true or false, or empty for what AWS's own variables
	// and the AWS profile say
	FIPS      = "use_fips_endpoint"
	DualStack = "use_dualstack_endpoint"
	// Guardrail applied to the replies: its id and version, both needed, whether it checks streamed text before it is shown, and how much
	// of why it acted it reports
	Guardrail          = "guardrail_identifier"
	GuardrailVersion   = "guardrail_version"
	GuardrailStreaming = "guardrail_stream_processing_mode"
	GuardrailTrace     = "guardrail_trace"
)
