package config

import generationconfig "github.com/lotekrelay/icebath/v2/internal/generation/config"

const (
	Key = generationconfig.ImageKey + ".openai"
	// Model is the config key for the OpenAI image model ID.
	Model = Key + ".model"
	// Quality is the config key for requested image quality (empty uses the model default).
	Quality = Key + ".quality"
	// Provider is the config key for the provider instance used by OpenAI image requests.
	Provider = Key + ".provider"
)

// Name is the OpenAI image service ID, and CodexAlias is the namespace for Codex OAuth state.
const (
	Name       = "openai"
	CodexAlias = "openai-codex"
)
