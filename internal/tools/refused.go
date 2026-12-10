package tools

import (
	"encoding/json"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Maximum rune length for a command result to be parsed as a pre-execution refusal envelope.
const refusalChars = 65_536

// Refused reports whether result indicates the call was refused before execution (via guardrail_refusal or a blocked/pending command envelope).
// Execution failures, generic errors, and hook blocks return false.
func Refused(def Def, result string) bool {
	if object := Object(result); object != nil && object[GuardrailRefusal] == true {
		return true
	}
	return def.Runs == RunsCommands && blockedCommand(result)
}

// blockedCommand reports whether result is a pre-execution refusal JSON envelope (empty output, exit_code -1 or 1, error key, and blocked/pending status).
func blockedCommand(result string) bool {
	if utf8.RuneCountInString(result) >= refusalChars || !strings.HasPrefix(strings.TrimLeftFunc(result, unicode.IsSpace), "{") {
		return false
	}
	var body map[string]any
	if json.Unmarshal([]byte(result), &body) != nil {
		return false
	}
	output, hasOutput := body["output"].(string)
	code, numbered := body["exit_code"].(float64)
	_, hasError := body["error"]
	status, _ := body["status"].(string)
	return hasOutput && output == "" && numbered && (code == -1 || code == 1) && hasError &&
		(status == "blocked" || status == "pending_approval" || body["approval_pending"] == true)
}
