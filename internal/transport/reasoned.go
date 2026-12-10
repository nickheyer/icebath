package transport

import (
	"strings"

	"github.com/dlclark/regexp2/v2"
)

// UnsupportedParam lists the words a provider puts beside the name of a request field it refuses
var UnsupportedParam = []string{
	"unsupported parameter", "unsupported_parameter", "not supported", "does not support",
	"doesn't support", "is deprecated for this model",
	"unknown parameter", "unrecognized request argument", "unrecognized parameter",
	"invalid parameter", "extra inputs are not permitted",
	"invalid option: expected one of",
}

var (
	// A reasoning field of a request named alone, never a part of a model id nor the word before "model"
	reasoningToken = regexp2.MustCompile(`(?<![\w\-/])(?:reasoning_effort|thinking_config|thinking_budget|enable_thinking|thinkingconfig`+
		`|thinkingbudget|reasoning|thinking|think)(?![\w\-/])(?!\s+models?\b)`, regexp2.None)
	// A body whose param or code names the reasoning field it refuses, whatever its message says
	reasoningParam = regexp2.MustCompile(`['"]param['"]\s*:\s*['"](?:reasoning(?:[._]effort)?|thinking(?:_config|_budget)?|enable_thinking)['"]`+
		`|invalid_reasoning_effort`, regexp2.None)
)

// Words beside a reasoning field that refuse the disabled reasoning rather than the field
var (
	reasoningRequired = []string{
		"mandatory", "cannot be disabled", "can't be disabled", "must be enabled", "is required", "always enabled", "cannot be turned off",
	}
	reasoningLevel    = []string{"must be one of", "invalid value for"}
	reasoningConflict = []string{"conflicting values", "both provided", "mutually exclusive", "cannot be used together"}
)

// WorkspaceReasoningRefusal reports a refusal of the reasoning effort by the account's workspace, which no other credential of it repairs
func WorkspaceReasoningRefusal(text string) bool {
	msg := strings.ToLower(text)
	return strings.Contains(msg, "reasoning_effort_not_allowed") ||
		strings.Contains(msg, "reasoning level isn't available for the selected model in your workspace")
}

// ReasoningLevelRefusal reports a refusal of the value of a reasoning field against the closed set of levels the route takes, such as
// none where the levels start at minimal: the field stays, and the request goes again at the least level the route takes
func ReasoningLevelRefusal(text string) bool {
	msg := strings.ToLower(text)
	token := matchOf(reasoningToken, msg)
	return token != nil && containsAny(matchNear([]rune(msg), token, 48, 96), reasoningLevel...)
}

// ReasoningRequiredRefusal reports a refusal to turn the model's reasoning off, or of the off level among the levels the route takes: the
// field is understood and only the disabled reasoning is refused
func ReasoningRequiredRefusal(text string) bool {
	msg := strings.ToLower(text)
	token := matchOf(reasoningToken, msg)
	if token == nil {
		return false
	}
	return containsAny(matchNear([]rune(msg), token, 48, 96), reasoningRequired...) || ReasoningLevelRefusal(msg)
}

// ReasoningFieldRefusal reports a refusal of a reasoning field by name: a body whose param or code names the field, or the field named
// beside an unsupported marker, or beside words that say two fields conflict. The request goes again without the disabled reasoning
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

// NamesQuota reports whether a refusal's text says an allowance is spent, its usage, credits, quota or spend, rather than a throttle that
// passes: an overload or a rate limit phrase is a throttle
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

// matchOf returns the first match of the expression in the text, nil for none
func matchOf(re *regexp2.Regexp, text string) *regexp2.Match {
	found, err := re.FindStringMatch(text)
	if err != nil {
		return nil
	}
	return found
}

// matchAfter returns the match of the expression after the one given, nil for none
func matchAfter(re *regexp2.Regexp, after *regexp2.Match) *regexp2.Match {
	found, err := re.FindNextMatch(after)
	if err != nil {
		return nil
	}
	return found
}

// matchNear returns the text from before characters ahead of the match to after characters past its end
func matchNear(runes []rune, m *regexp2.Match, before, after int) string {
	start := max(0, m.RuneIndex-before)
	end := min(len(runes), m.RuneIndex+m.RuneLength+after)
	return string(runes[start:end])
}
