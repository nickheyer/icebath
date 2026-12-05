package config

import (
	"encoding/json"
	"maps"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
)

const (
	Key              = "auxiliary"
	FreeOnly         = Key + ".free_only"
	OpenRouterModel  = Key + ".openrouter_model"
	TransientRetries = Key + ".transient_retries"
)

// DefaultOpenRouterModel is the free model side jobs use on OpenRouter.
const DefaultOpenRouterModel = "nvidia/nemotron-3-ultra-550b-a55b:free"

// Names of the settings every task keeps below its own key
const (
	// Provider of the profile the task runs on, by its id, or one of the choices below
	Provider          = "provider"
	Model             = "model"
	Timeout           = "timeout"
	NoProgressTimeout = "no_progress_timeout"
	ReasoningEffort   = "reasoning_effort"
	ExtraBody         = "extra_body"
	FallbackChain     = "fallback_chain"
	// The tier the provider serves the job at, by the words of speed: normal, slow, fast or ultrafast
	Speed = "speed"
)

// Choices a task's provider setting holds besides the ids of the profile's providers, each starting with @, which no id does
const (
	// Auto picks a model automatically, starting with the session's main model
	Auto = "@auto"
	// The provider of the session the job is for
	Main = "@session"
)

// Task that looks at images, the one every tool that hands the helper an image calls, and the setting of how varied its descriptions are
const (
	Vision      = "vision"
	Temperature = "temperature"
)

// Kinds of thing a setting names that the pages of the models the agent uses offer pickers for, by the name a setting gives in Picks
const (
	// How hard the model kept with the setting thinks, picked from the efforts that model has: the model at the same place as the setting,
	// otherwise the agent's
	PickEffort = "effort"
)

// The value of one extra request field, as a list of names and values asks for it: text, a number, true or false, or JSON for a list or a
// group of values
var RequestField = config.Setting{Title: "Value", About: "The value sent for this field.",
	Help: "Text, a number, true or false, or JSON.", Default: ""}

// A value of an extra request field as it is sent: text that reads as JSON, such as 0.2, true or {"order": ["groq"]}, taken as that JSON,
// any other value as it is
func FieldValue(value any) any {
	text, ok := value.(string)
	if !ok {
		return value
	}
	var decoded any
	if json.Unmarshal([]byte(strings.TrimSpace(text)), &decoded) == nil {
		return decoded
	}
	return value
}

// Write of the extra request fields kept under the table, the whole set or one field, each value kept as it is sent
func WriteFields(table string) func(cfg *config.Config, key string, value any) (bool, error) {
	return func(cfg *config.Config, key string, value any) (bool, error) {
		if fields, ok := value.(map[string]any); ok && key == table {
			kept := maps.Clone(fields)
			for name, field := range kept {
				kept[name] = FieldValue(field)
			}
			return true, cfg.Set(key, kept)
		}
		return true, cfg.Set(key, FieldValue(value))
	}
}
