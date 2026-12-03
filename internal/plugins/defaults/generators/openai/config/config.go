package config

import generationconfig "github.com/nickheyer/icebath/v2/internal/generation/config"

const (
	Key = generationconfig.ImageKey + ".openai"
	// Tier or model id OpenAI draws with
	Model = Key + ".model"
	// Provider of the profile whose address and key the requests take
	Provider = Key + ".provider"

	CodexKey   = generationconfig.ImageKey + ".openai-codex"
	CodexModel = CodexKey + ".model"
)

// Names of the two services
const (
	Name  = "openai"
	Codex = "openai-codex"
)

// DefaultModel is both services' default quality tier.
const DefaultModel = "gpt-image-2-medium"
