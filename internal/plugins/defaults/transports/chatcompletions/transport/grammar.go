package transport

import (
	"net/http"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tools/schema"
)

// Whether a llama.cpp server refused the request for a schema of its tools it could not turn into a grammar
func refusesGrammar(failure *provider.APIError) bool {
	if failure.StatusCode != http.StatusBadRequest {
		return false
	}
	text := strings.ToLower(failure.Message + " " + errorText(failure.Err))
	return strings.Contains(text, "error parsing grammar") || strings.Contains(text, "json-schema-to-grammar") ||
		strings.Contains(text, "unable to generate parser") && strings.Contains(text, "template") ||
		strings.Contains(text, "invalid json schema") && strings.Contains(text, "regex")
}

// The body with the regular expressions and formats of its tools' schemas left out, as the tools host's schema.Plain leaves them out, the
// body given left as it was; false when they held none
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
