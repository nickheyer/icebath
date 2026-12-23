package tools

import (
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// SummaryText formats args[key] for a pruned result summary line, falling back to fallback if missing or nil.
func SummaryText(args map[string]any, key, fallback string) string {
	value, ok := args[key]
	if !ok || value == nil {
		return fallback
	}
	if s, ok := value.(string); ok {
		return s
	}
	data, _ := json.Marshal(value)
	return string(data)
}

// SummaryClip returns s unchanged if at or below limit runes, otherwise its first keep runes followed by "...".
func SummaryClip(s string, limit, keep int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return strs.Head(s, keep) + "..."
}

// SummaryFailure returns a " FAILED" suffix (with up to 80 runes of the error line) if content is a JSON object
// reporting an error or success=false, or "" otherwise.
func SummaryFailure(content string) string {
	var payload map[string]any
	if json.Unmarshal([]byte(content), &payload) != nil {
		return ""
	}
	failure, hasError := payload["error"]
	success, hasSuccess := payload["success"]
	if !(hasError && config.Truthy(failure)) && !(hasSuccess && success == false) {
		return ""
	}
	if config.Truthy(failure) {
		if preview := strs.Head(strs.Line(fmt.Sprint(failure)), 80); preview != "" {
			return " FAILED: " + preview
		}
	}
	return " FAILED"
}
