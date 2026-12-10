package tools

import (
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// SummaryText returns the text of an argument for the line a pruned result is kept as: a text as it is, any other value as JSON, and the
// fallback for an argument that is absent or null.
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

// SummaryClip returns the text as it is up to limit code points, and past that its first keep code points and an ellipsis.
func SummaryClip(s string, limit, keep int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return strs.Head(s, keep) + "..."
}

// SummaryFailure returns the suffix the line of a pruned result carries when the result is a JSON object that reports a failure with an
// error or with success false: " FAILED", and the first 80 code points of the error on one line after a colon when it has one. Empty for a
// result that reports none.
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
