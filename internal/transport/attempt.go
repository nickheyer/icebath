package transport

import (
	"cmp"
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/provider"
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
)

// offEfforts lists reasoning effort values that disable reasoning.
var offEfforts = []string{"none", "disabled", "off"}

// Attempted inspects a serialized request body for mode and reports requested prompt caching
// and reasoning settings. It returns a zero Attempt if body is not a JSON object.
func Attempted(mode provider.APIMode, body []byte) provider.Attempt {
	var payload map[string]any
	if json.Unmarshal(body, &payload) != nil || payload == nil {
		return provider.Attempt{}
	}
	if mode == provider.ModeGeminiNative {
		// Code Assist envelopes wrap the Gemini request under "request".
		if inner, ok := payload["request"].(map[string]any); ok {
			payload = inner
		}
	}
	key, tools, toolsAt := "cache_control", blocksOf(payload["tools"]), payload["tools"]
	if mode == provider.ModeBedrockConverse {
		config, _ := payload["toolConfig"].(map[string]any)
		key, tools, toolsAt = "cachePoint", blocksOf(config["tools"]), payload["toolConfig"]
	}
	messages := blocksOf(payload["messages"])
	blocks := slices.Concat(blocksOf(payload["system"]), messages[:min(2, len(messages))], messages[max(0, len(messages)-4):],
		tools[max(0, len(tools)-1):])
	var a provider.Attempt
	for _, block := range blocks {
		a.Marker = shorterLife(a.Marker, markerLife(block, key))
	}
	a.Marked = marks(payload["system"], key) || marks(toolsAt, key) || marks(payload["messages"], key)
	if options, ok := wireField(payload, "prompt_cache_options").(map[string]any); ok {
		a.Tier, _ = options["ttl"].(string)
	}
	a.Retention, _ = wireField(payload, "prompt_cache_retention").(string)
	fields, _ := payload["additionalModelRequestFields"].(map[string]any)
	generation, _ := payload["generationConfig"].(map[string]any)
	thinking, _ := generation["thinkingConfig"].(map[string]any)
	if budget, ok := thinking["thinkingBudget"].(float64); ok && budget > 0 {
		a.Budget = true
	}
	a.Budget = a.Budget || budgetAsked(wireField(payload, "thinking")) || budgetAsked(fields["thinking"])
	output, _ := payload["output_config"].(map[string]any)
	modelOutput, _ := fields["output_config"].(map[string]any)
	a.Effort = reasoningAsked(wireField(payload, "reasoning")) || effortAsked(payload["reasoning_effort"]) ||
		effortAsked(extraBody(payload)["reasoning_effort"]) || effortAsked(output["effort"]) || effortAsked(modelOutput["effort"]) ||
		configAsked(fields["reasoningConfig"]) || effortAsked(thinking["thinkingLevel"])
	return a
}

// blocksOf returns value as a slice, or nil otherwise.
func blocksOf(value any) []any {
	list, _ := value.([]any)
	return list
}

// extraBody returns payload["extra_body"] as a map, or nil if absent.
func extraBody(payload map[string]any) map[string]any {
	extra, _ := payload["extra_body"].(map[string]any)
	return extra
}

// wireField returns payload[key] if present, or falls back to extra_body[key].
func wireField(payload map[string]any, key string) any {
	if value, ok := payload[key]; ok {
		return value
	}
	return extraBody(payload)[key]
}

// markerLife returns the shortest cache marker TTL under key on block and its content parts.
func markerLife(block any, key string) string {
	object, ok := block.(map[string]any)
	if !ok {
		return ""
	}
	found := ""
	for _, part := range append([]any{object}, blocksOf(object["content"])...) {
		holder, ok := part.(map[string]any)
		if !ok {
			continue
		}
		if marker, ok := holder[key].(map[string]any); ok {
			ttl, _ := marker["ttl"].(string)
			found = shorterLife(found, cmp.Or(ttl, transportconfig.CacheShort))
		}
	}
	return found
}

// shorterLife returns the shorter of two cache TTLs, treating unknown values as shorter than known tiers.
func shorterLife(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	rank := func(tier string) int { return slices.Index(provider.WriteTiers[:], tier) }
	if rank(b) < rank(a) {
		return b
	}
	return a
}

// marks reports whether a cache marker under key appears anywhere in value.
func marks(value any, key string) bool {
	switch typed := value.(type) {
	case map[string]any:
		if _, ok := typed[key]; ok {
			return true
		}
		for _, inner := range typed {
			if marks(inner, key) {
				return true
			}
		}
	case []any:
		for _, inner := range typed {
			if marks(inner, key) {
				return true
			}
		}
	}
	return false
}

// budgetAsked reports whether value enables thinking with budget_tokens.
func budgetAsked(value any) bool {
	thinking, ok := value.(map[string]any)
	if !ok || thinking["type"] != "enabled" {
		return false
	}
	_, ok = thinking["budget_tokens"]
	return ok
}

// effortIsOff reports whether effort disables reasoning.
func effortIsOff(effort string) bool {
	return slices.Contains(offEfforts, strings.ToLower(strings.TrimSpace(effort)))
}

// effortAsked reports whether value is a non-empty reasoning effort that does not disable reasoning.
func effortAsked(value any) bool {
	effort, ok := value.(string)
	return ok && strings.TrimSpace(effort) != "" && !effortIsOff(effort)
}

// reasoningAsked reports whether a reasoning object is enabled with effort not turned off.
func reasoningAsked(value any) bool {
	reasoning, ok := value.(map[string]any)
	if !ok {
		return false
	}
	if enabled, said := reasoning["enabled"]; said && enabled != true {
		return false
	}
	effort, named := reasoning["effort"].(string)
	return !named || !effortIsOff(effort)
}

// configAsked reports whether a Bedrock reasoningConfig is enabled with maxReasoningEffort not turned off.
func configAsked(value any) bool {
	config, ok := value.(map[string]any)
	if !ok {
		return false
	}
	if kind, _ := config["type"].(string); strings.EqualFold(kind, "disabled") {
		return false
	}
	effort, named := config["maxReasoningEffort"].(string)
	return !named || !effortIsOff(effort)
}

// idFamily extracts the leading letter prefix before '-' or '_' in a response ID.
var idFamily = regexp.MustCompile(`^([A-Za-z]+)[-_]`)

// Upstream identifies the backend provider from a router reply's "provider" field or response ID prefix.
func Upstream(reply map[string]any) string {
	if name, ok := reply["provider"].(string); ok && name != "" {
		return name
	}
	if id, ok := reply["id"].(string); ok {
		if m := idFamily.FindStringSubmatch(id); m != nil {
			return m[1]
		}
	}
	return ""
}
