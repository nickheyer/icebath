package config

import "github.com/lotekrelay/icebath/v2/internal/config"

const (
	Name    = "bedrock"
	Title   = "AWS Bedrock"
	BaseURL = "https://bedrock-runtime.us-east-1.amazonaws.com"
)

const (
	APIKeyEnv  = "AWS_BEARER_TOKEN_BEDROCK"
	BaseURLEnv = "BEDROCK_BASE_URL"
	// MessagesBaseURLEnv overrides the Bedrock runtime URL for the Anthropic Messages API.
	MessagesBaseURLEnv = "ANTHROPIC_BEDROCK_BASE_URL"
)

// Provider setting keys.
const (
	// Region used for signing and routing requests.
	Region = "region"
	// AWS shared config profile for authentication.
	Profile = "aws_profile"
	// Explicit AWS credentials file path for an account.
	CredentialsPath = "credentials_path"
	// Marker recording how a scanned AWS account authenticates.
	Source = "aws_source"
	// FIPS and DualStack control AWS FIPS and dual-stack endpoint usage ("true", "false", or "" for AWS defaults).
	FIPS      = "use_fips_endpoint"
	DualStack = "use_dualstack_endpoint"
	// Guardrail settings configure Bedrock guardrails on responses and trace reporting.
	Guardrail          = "guardrail_identifier"
	GuardrailVersion   = "guardrail_version"
	GuardrailStreaming = "guardrail_stream_processing_mode"
	GuardrailTrace     = "guardrail_trace"
)

// KeyFile is the account setting for an explicit AWS credentials file path.
var KeyFile = config.Setting{Key: CredentialsPath, Title: "Credentials file", About: "Path to an AWS credentials file for this account.",
	Default: "", Empty: true, Path: &config.Path{Kind: config.PathFile, Exists: true}}
