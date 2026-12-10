package transport

import (
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tools/schema"
)

// Whether the server refused the request for a pattern or format in its tools' schemas, which it could not turn into a grammar or does not
// take, as the classifier reads the refusal
func refusesGrammar(failure *provider.APIError) bool {
	return failure.Reason == provider.ReasonGrammar
}

// The body with the regular expressions and formats of its tools' schemas left out, as the tools host's schema.Plain leaves them out, the
// body given left as it was. false when they held none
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
