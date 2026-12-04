package policy

import (
	"regexp"
	"strings"
)

const (
	// Word of a failure nothing tells the kind of
	unknown = "unknown"
	// Word of a reply stopped at the limit of its time, which the runtime gives it
	deadline = "turn_deadline_exceeded"
)

// Words turn.failed tells the kind of a failure by: the kinds of failure of a provider, as the runner reports the one that ended a reply,
// and the reply stopped at its limit
var kinds = map[string]bool{"auth": true, "rate_limit": true, "quota": true, "context_overflow": true, "invalid_request": true,
	"model_not_found": true, "server": true, "network": true, "content_filter": true, "empty_response": true, unknown: true, deadline: true}

// How the text of a provider's failure gives its status
const coded = `(?:error code:?\s*|status(?:\s*code)?:?\s*|http\s*)`

// What the text of a failure says of its kind, the first rule that matches naming it: the words providers answer with, and the words
// icebath tells each kind of failure of a provider in
var rules = []struct {
	pattern *regexp.Regexp
	kind    string
}{
	{regexp.MustCompile(`(?i)authentication_error|invalid api key|did not accept the account|no access token|no llm provider configured|` +
		`missing config|no provider (?:is ready|named)|has no provider|` + coded + `(?:401|403)\b`), "auth"},
	{regexp.MustCompile(`(?i)` + coded + `402\b|out of funds|out of credit|quota|\bbalance\b|billing`), "quota"},
	{regexp.MustCompile(`(?i)` + coded + `429\b|rate.?limit|limiting requests|too many requests`), "rate_limit"},
	{regexp.MustCompile(`(?i)` + coded + `5\d{2}\b|server[ _]?error|overloaded|had an internal error`), "server"},
	{regexp.MustCompile(`(?i)context length|context_overflow|maximum context|context window|session is too long|` + coded + `413\b`),
		"context_overflow"},
	{regexp.MustCompile(`(?i)model .*(?:not found|does not exist)|model_not_found|does not have the model|` + coded + `404\b`),
		"model_not_found"},
	{regexp.MustCompile(`(?i)safety filter|content[ _]?filter|content[ _]policy`), "content_filter"},
	{regexp.MustCompile(`(?i)empty reply|empty response|empty_response`), "empty_response"},
	{regexp.MustCompile(`(?i)could not get an answer from|connection (?:refused|reset)|no such host|network is unreachable|i/o timeout|` +
		`tls handshake`), "network"},
	{regexp.MustCompile(`(?i)invalid_request|` + coded + `4\d{2}\b`), "invalid_request"},
}

// What a failure is called in turn.failed: the word given when it is one of the provider's kinds, otherwise worked out from the text,
// unknown when nothing in it tells
func Reason(cause, text string) string {
	if word := strings.TrimSpace(cause); kinds[word] && word != unknown {
		return word
	}
	for _, rule := range rules {
		if rule.pattern.MatchString(text) {
			return rule.kind
		}
	}
	return unknown
}
