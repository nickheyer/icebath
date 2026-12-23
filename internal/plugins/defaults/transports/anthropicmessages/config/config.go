package config

import transportconfig "github.com/lotekrelay/icebath/v2/internal/transport/config"

const (
	Key = transportconfig.Key + ".anthropic_messages"
	// MaxTokens sets the default max_tokens when a request omits it (0 uses the model limit).
	MaxTokens = Key + ".max_tokens"
	// Fallbacks enables Anthropic server-side fallback models on rejected requests.
	Fallbacks = Key + ".fallbacks"
	// BedrockBaseURL overrides the default regional Bedrock runtime URL (for example, a VPC endpoint).
	BedrockBaseURL = Key + ".bedrock_base_url"
)

const BedrockBaseURLEnv = "ANTHROPIC_BEDROCK_BASE_URL"
