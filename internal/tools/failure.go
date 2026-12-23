package tools

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// GuardrailRefusal marks a JSON refusal for a redundant call, which is not treated as an execution failure.
const GuardrailRefusal = "guardrail_refusal"

var (
	failureMarker = lazyRegexp(`(?i)"(?:error|failed)"`)
	emptyValue    = lazyRegexp(`^\s*:\s*(?:null|false|0|""|\[\]|\{\})\s*(?:[,}\]]|$)`)
)

// Object parses result as a JSON object, returning nil if invalid.
func Object(result string) map[string]any {
	var object map[string]any
	if json.Unmarshal([]byte(strings.TrimSpace(result)), &object) != nil {
		return nil
	}
	return object
}

// Failure reports whether a result of def indicates failure and returns a short reason label. A result proving def's file change
// landed and a guardrail refusal are not failures, and a tool whose result reports a command's exit code (Def.Exits) failed exactly
// when that code is non-zero.
func Failure(def Def, result string) (bool, string) {
	if Proved(def, result) {
		return false, ""
	}
	return failure(def.Exits, result)
}

// Proved reports whether an error-free result of def proves its file change landed, as judged by Def.Lands.
func Proved(def Def, result string) bool {
	if def.Lands == nil {
		return false
	}
	object := Object(result)
	return object != nil && !config.Truthy(object["error"]) && def.Lands(object)
}

// failure judges a result that proves no landed change: exits reports that the result carries a command's exit code.
func failure(exits bool, result string) (bool, string) {
	object := Object(result)
	if object != nil && object[GuardrailRefusal] == true {
		return false, ""
	}
	if exits {
		code, ok := object["exit_code"]
		if !ok || code == nil {
			return false, ""
		}
		if n, number := code.(float64); number && n == float64(int64(n)) {
			return n != 0, fmt.Sprintf("exit %d", int64(n))
		}
		return true, fmt.Sprintf("exit %v", code)
	}
	if object != nil {
		success, typed := object["success"].(bool)
		value := object["error"]
		if !config.Truthy(value) {
			value = object["message"]
		}
		_, named := object["error"]
		return config.Truthy(value) && (typed && !success || named) || shapeFailure(object), "error"
	}
	head := result[:min(len(result), 600)]
	emptyPattern := emptyValue()
	for _, at := range failureMarker().FindAllStringIndex(head, -1) {
		if at[0] < 500 && !emptyPattern.MatchString(head[at[1]:]) {
			return true, "error"
		}
	}
	return strings.HasPrefix(result, "Error"), "error"
}

// shapeFailure reports whether a JSON object result failed via status ("failed"/"error") or if every item in results failed.
func shapeFailure(object map[string]any) bool {
	if status, ok := object["status"]; ok && status != nil {
		if s := strings.ToLower(fmt.Sprint(status)); s == "failed" || s == "error" {
			return true
		}
	}
	items, ok := object["results"].([]any)
	if !ok || len(items) == 0 {
		return false
	}
	for _, item := range items {
		entry, ok := item.(map[string]any)
		if !ok || !config.Truthy(entry["error"]) {
			return false
		}
	}
	return true
}

// ErrorText extracts the non-empty "error" field from a JSON object result (as raw text or JSON), or "" if absent.
func ErrorText(result string) string {
	var body map[string]json.RawMessage
	if json.Unmarshal([]byte(strings.TrimSpace(result)), &body) != nil {
		return ""
	}
	raw, ok := body["error"]
	if !ok {
		return ""
	}
	var value any
	if json.Unmarshal(raw, &value) != nil || !config.Truthy(value) {
		return ""
	}
	if text, ok := value.(string); ok {
		return text
	}
	return string(raw)
}
