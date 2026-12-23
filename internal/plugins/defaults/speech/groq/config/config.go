package config

import speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"

const (
	Name        = "groq"
	Key         = speechconfig.STT + "." + Name
	BaseURL     = Key + "." + speechconfig.BaseURL
	Language    = Key + ".language"
	Model       = Key + "." + speechconfig.ModelKey
	MaxRetries  = Key + ".max_retries"
	Timeout     = Key + ".timeout"
	DefaultBase = "https://api.groq.com/openai/v1"
	KeyEnv      = "GROQ_API_KEY"
	BaseURLEnv  = "GROQ_BASE_URL"
	ModelEnv    = "STT_GROQ_MODEL"
)
