package transport

import (
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tools/schema"
)

// refusesGrammar reports whether the server rejected a tool schema pattern or format it could not compile into a grammar.
func refusesGrammar(failure *provider.APIError) bool {
	return failure.Reason == provider.ReasonGrammar
}

// grammarless returns a shallow copy of body with regex patterns and formats stripped from tool parameter schemas.
// It returns body and false when no schema changes are needed.
func grammarless(body map[string]any) (map[string]any, bool) {
	tools, ok := body["tools"].([]map[string]any)
	if !ok {
		return body, false
	}
	plain := make([]map[string]any, len(tools))
	changed := false
	for i, tool := range tools {
		plain[i] = tool
		function, ok := tool["function"].(map[string]any)
		if !ok {
			continue
		}
		parameters, ok := function["parameters"].(map[string]any)
		if !ok {
			continue
		}
		stripped, did := schema.Plain(parameters)
		if !did {
			continue
		}
		changed = true
		fn := make(map[string]any, len(function))
		for key, value := range function {
			fn[key] = value
		}
		fn["parameters"] = stripped
		copied := make(map[string]any, len(tool))
		for key, value := range tool {
			copied[key] = value
		}
		copied["function"] = fn
		plain[i] = copied
	}
	if !changed {
		return body, false
	}
	out := make(map[string]any, len(body))
	for key, value := range body {
		out[key] = value
	}
	out["tools"] = plain
	return out, true
}
