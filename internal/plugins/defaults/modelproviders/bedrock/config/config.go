package config

import "github.com/nickheyer/icebath/v2/internal/config"

const (
	Name    = "bedrock"
	Title   = "AWS Bedrock"
	BaseURL = "https://bedrock-runtime.us-east-1.amazonaws.com"
)

const (
	APIKeyEnv  = "AWS_BEARER_TOKEN_BEDROCK"
	BaseURLEnv = "BEDROCK_BASE_URL"
	// MessagesBaseURLEnv is the variable for the Anthropic Messages API's Bedrock URL setting. That setting sends the API's Bedrock requests
	// to an address in place of the runtime host.
	MessagesBaseURLEnv = "ANTHROPIC_BEDROCK_BASE_URL"
)

// Provider setting names, below the provider's name
const (
	// Region requests are signed for and sent to
	Region = "region"
	// AWS shared config profile for the provider's sign-in
	Profile = "aws_profile"
	// Explicit AWS credentials file path for an account
	CredentialsPath = "credentials_path"
	// Explicit marker recording how a scanned AWS account authenticates
	Source = "aws_source"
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

// KeyFile is the account setting for an explicit AWS credentials file path.
var KeyFile = config.Setting{Key: CredentialsPath, Title: "Credentials file", About: "Path to an AWS credentials file for this account.",
	Default: "", Empty: true, Path: &config.Path{Kind: config.PathFile, Exists: true}}
