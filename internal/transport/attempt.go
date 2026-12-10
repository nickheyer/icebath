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

// Efforts that ask for no reasoning
var offEfforts = []string{"none", "disabled", "off"}

// Attempted returns what the body of one attempt sent on the API mode asks of the provider's prompt cache and reasoning. Marker is the
// shortest lifetime of the cache markers the planner places, read where it places them: the system blocks, the first two and the last four
// messages with their content parts, and the last tool. A cache_control marker with no ttl, or a Bedrock Converse cachePoint with none,
// lasts 5m. Marked reports a marker anywhere in the system prompt, the tools or the messages. Tier is the prompt_cache_options ttl and
// Retention the prompt_cache_retention the body asks, at its top or in its extra_body. Budget reports reasoning asked as a token budget:
// thinking enabled with budget_tokens, at the body's top, in its extra_body or in Bedrock's model fields, or a positive Gemini thinkingBudget.
// Effort reports a reasoning effort asked and not turned off: a reasoning object that is not disabled, a reasoning_effort, an output_config
// effort, a Bedrock reasoningConfig or a Gemini thinkingLevel. A body that is no JSON object asks nothing
func Attempted(mode provider.APIMode, body []byte) provider.Attempt {
	var payload map[string]any
	if json.Unmarshal(body, &payload) != nil || payload == nil {
		return provider.Attempt{}
	}
	if mode == provider.ModeGeminiNative {
		// A Code Assist envelope holds the Gemini request under request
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

// blocksOf returns the value as a list, nil for any other value
func blocksOf(value any) []any {
	list, _ := value.([]any)
	return list
}

// extraBody returns the body's extra_body, nil when it has none
func extraBody(payload map[string]any) map[string]any {
	extra, _ := payload["extra_body"].(map[string]any)
	return extra
}

// wireField returns the field at the top of the body when the body has it there, else the field of its extra_body
func wireField(payload map[string]any, key string) any {
	if value, ok := payload[key]; ok {
		return value
	}
	return extraBody(payload)[key]
}

// markerLife returns the shortest lifetime of the cache markers under the key on the block and on its content parts, empty for none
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

// shorterLife returns the shorter of two marker lifetimes, the one of the two that is set when the other is empty. A lifetime that
// provider.WriteTiers does not name counts as shorter than every one it names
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

// marks reports whether a cache marker under the key sits anywhere in the value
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

// budgetAsked reports thinking enabled with a budget_tokens field
func budgetAsked(value any) bool {
	thinking, ok := value.(map[string]any)
	if !ok || thinking["type"] != "enabled" {
		return false
	}
	_, ok = thinking["budget_tokens"]
	return ok
}

// effortIsOff reports an effort that asks for no reasoning
func effortIsOff(effort string) bool {
	return slices.Contains(offEfforts, strings.ToLower(strings.TrimSpace(effort)))
}

// effortAsked reports an effort given as text that does not turn reasoning off
func effortAsked(value any) bool {
	effort, ok := value.(string)
	return ok && strings.TrimSpace(effort) != "" && !effortIsOff(effort)
}

// reasoningAsked reports a reasoning object that is enabled, as it is when it does not say, and whose effort, when it names one, does not
// turn reasoning off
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

// configAsked reports a Bedrock reasoning config that is not disabled and whose most effort, when it names one, does not turn reasoning off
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

// The family of a response id, the letters before its first dash or underscore
var idFamily = regexp.MustCompile(`^([A-Za-z]+)[-_]`)

// Upstream returns who served a reply behind a router, as far as the reply tells: the provider field a router names it in, else the family
// of the reply's id, as one model served by two upstreams gives ids of two families and each upstream keeps its own cache. Empty when the
// reply tells neither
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
