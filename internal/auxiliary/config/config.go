package config

import (
	"encoding/json"
	"maps"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

const (
	Key              = "auxiliary"
	FreeOnly         = Key + ".free_only"
	TransientRetries = Key + ".transient_retries"
)

// Setting keys common to every task section.
const (
	// Provider ID from the profile, or one of the special routing tokens below.
	Provider          = "provider"
	Model             = "model"
	Timeout           = "timeout"
	NoProgressTimeout = "no_progress_timeout"
	ReasoningEffort   = "reasoning_effort"
	ExtraBody         = "extra_body"
	FallbackChain     = "fallback_chain"
	// Provider speed tier: normal, slow, fast, or ultrafast.
	Speed = "speed"
)

// Special provider selector values prefixed with '@' so they never collide with provider IDs.
const (
	// Auto selects a model automatically, starting with the session's main model.
	Auto = "@auto"
	// Main uses the current session's provider.
	Main = "@session"
)

// Vision task name and its temperature setting key.
const (
	Vision      = "vision"
	Temperature = "temperature"
)

// Picker identifiers used in config.Setting.Picks.
const (
	// PickEffort selects reasoning effort from the choices supported by the configured model.
	PickEffort = "effort"
)

// RequestField defines the value schema for entries under ExtraBody.
var RequestField = config.Setting{Title: "Value", About: "The value sent for this field.",
	Help: "Text, a number, true or false, or JSON.", Default: ""}

// FieldValue parses JSON-formatted string values (such as numbers, booleans, arrays, or objects)
// and returns non-JSON strings or non-string values unchanged.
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

// WriteFields returns a config write guard that normalizes ExtraBody values under table.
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
