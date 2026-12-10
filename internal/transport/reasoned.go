package transport

import (
	"strings"

	"github.com/dlclark/regexp2/v2"
)

// UnsupportedParam lists substrings providers emit when rejecting a request field.
var UnsupportedParam = []string{
	"unsupported parameter", "unsupported_parameter", "not supported", "does not support",
	"doesn't support", "is deprecated for this model",
	"unknown parameter", "unrecognized request argument", "unrecognized parameter",
	"invalid parameter", "extra inputs are not permitted",
	"invalid option: expected one of",
}

var (
	// Reasoning field identifiers (excluding model ID substrings and phrases preceding "model").
	reasoningToken = regexp2.MustCompile(`(?<![\w\-/])(?:reasoning_effort|thinking_config|thinking_budget|enable_thinking|thinkingconfig`+
		`|thinkingbudget|reasoning|thinking|think)(?![\w\-/])(?!\s+models?\b)`, regexp2.None)
	// Structured param or error_code entries identifying a reasoning field.
	reasoningParam = regexp2.MustCompile(`['"]param['"]\s*:\s*['"](?:reasoning(?:[._]effort)?|thinking(?:_config|_budget)?|enable_thinking)['"]`+
		`|invalid_reasoning_effort`, regexp2.None)
)

// Phrases near a reasoning field distinguishing mandatory-reasoning or conflict errors from unsupported-field errors.
var (
	reasoningRequired = []string{
		"mandatory", "cannot be disabled", "can't be disabled", "must be enabled", "is required", "always enabled", "cannot be turned off",
	}
	reasoningLevel    = []string{"must be one of", "invalid value for"}
	reasoningConflict = []string{"conflicting values", "both provided", "mutually exclusive", "cannot be used together"}
)

// WorkspaceReasoningRefusal reports whether text indicates a workspace policy prohibiting the requested reasoning effort.
func WorkspaceReasoningRefusal(text string) bool {
	msg := strings.ToLower(text)
	return strings.Contains(msg, "reasoning_effort_not_allowed") ||
		strings.Contains(msg, "reasoning level isn't available for the selected model in your workspace")
}

// ReasoningLevelRefusal reports whether text rejects a reasoning level against an allowed enum (e.g. "none" when "minimal" is required).
func ReasoningLevelRefusal(text string) bool {
	msg := strings.ToLower(text)
	token := matchOf(reasoningToken, msg)
	return token != nil && containsAny(matchNear([]rune(msg), token, 48, 96), reasoningLevel...)
}

// ReasoningRequiredRefusal reports whether text rejects disabling reasoning on a model where reasoning is mandatory.
func ReasoningRequiredRefusal(text string) bool {
	msg := strings.ToLower(text)
	token := matchOf(reasoningToken, msg)
	if token == nil {
		return false
	}
	return containsAny(matchNear([]rune(msg), token, 48, 96), reasoningRequired...) || ReasoningLevelRefusal(msg)
}

// ReasoningFieldRefusal reports whether text rejects a reasoning parameter by name or due to mutually exclusive parameters.
func ReasoningFieldRefusal(text string) bool {
	msg := strings.ToLower(text)
	if found, err := reasoningParam.MatchString(msg); err == nil && found {
		return true
	}
	token := matchOf(reasoningToken, msg)
	if token == nil {
		return false
	}
	runes := []rune(msg)
	if strings.Contains(matchNear(runes, token, 32, 32), "unsupported") || containsAny(msg, UnsupportedParam...) {
		return true
	}
	for ; token != nil; token = matchAfter(reasoningToken, token) {
		if containsAny(matchNear(runes, token, 64, 96), reasoningConflict...) {
			return true
		}
	}
	return false
}

// NamesQuota reports whether text indicates an exhausted allowance (credits, quota, spend) rather than a transient rate limit.
func NamesQuota(text string) bool {
	msg := strings.ToLower(text)
	if msg == "" || containsAny(msg, overloaded...) {
		return false
	}
	if strings.Contains(msg, "usage_limit_reached") || containsAny(msg, accountWall...) {
		return true
	}
	return containsAny(msg, usageLimit...) && !containsAny(msg, rateLimit...)
}

// matchOf returns the first regexp2 match in text, or nil.
func matchOf(re *regexp2.Regexp, text string) *regexp2.Match {
	found, err := re.FindStringMatch(text)
	if err != nil {
		return nil
	}
	return found
}

// matchAfter returns the next regexp2 match after after, or nil.
func matchAfter(re *regexp2.Regexp, after *regexp2.Match) *regexp2.Match {
	found, err := re.FindNextMatch(after)
	if err != nil {
		return nil
	}
	return found
}

// matchNear returns the substring around m bounded by before and after runes.
func matchNear(runes []rune, m *regexp2.Match, before, after int) string {
	start := max(0, m.RuneIndex-before)
	end := min(len(runes), m.RuneIndex+m.RuneLength+after)
	return string(runes[start:end])
}
