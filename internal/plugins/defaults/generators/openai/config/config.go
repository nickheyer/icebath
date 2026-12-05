package config

import generationconfig "github.com/nickheyer/icebath/v2/internal/generation/config"

const (
	Key = generationconfig.ImageKey + ".openai"
	// Model is the setting for OpenAI's image model id.
	Model = Key + ".model"
	// Quality is the setting for the requested image quality. It is empty to use the model's default.
	Quality = Key + ".quality"
	// Provider is the setting for the profile's provider that gives the requests their address and key.
	Provider = Key + ".provider"

	CodexKey     = generationconfig.ImageKey + ".openai-codex"
	CodexModel   = CodexKey + ".model"
	CodexQuality = CodexKey + ".quality"
)

// Names of the two services
const (
	Name  = "openai"
	Codex = "openai-codex"
)
