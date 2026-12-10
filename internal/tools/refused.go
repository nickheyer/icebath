package tools

import (
	"encoding/json"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Code points a result of a tool that runs commands stays under to be read as the envelope of a command refused before it ran
const refusalChars = 65_536

// Refused reports whether a call's result says the call was refused before it ran, the evidence a turn counts to tell a turn whose every
// attempted call was refused: a result that carries the guardrail refusal mark, and for a tool that runs commands the envelope of a command
// that a guard or the approvals blocked, or that waits on the user's approval. A failure of a call that ran, an error and a hook's block are
// no refusals.
func Refused(def Def, result string) bool {
	if object := Object(result); object != nil && object[GuardrailRefusal] == true {
		return true
	}
	return def.Runs == RunsCommands && blockedCommand(result)
}

// Whether a result is the envelope of a command that never ran: a JSON object with empty output, exit code -1 for the approvals or the
// working folder and 1 for a guard, an error, and a blocked or waiting status or the mark of a pending approval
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
