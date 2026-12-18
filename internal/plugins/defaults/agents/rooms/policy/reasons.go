package policy

import (
	"regexp"
	"strings"
	"sync"
)

const (
	// unknown is the fallback failure reason when no known kind matches.
	unknown = "unknown"
	// deadline is the failure reason when a turn exceeds its time limit.
	deadline = "turn_deadline_exceeded"
)

// kinds lists all valid turn.failed reason codes.
var kinds = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"auth": true, "rate_limit": true, "quota": true, "context_overflow": true, "invalid_request": true,
		"model_not_found": true, "server": true, "network": true, "content_filter": true, "empty_response": true, unknown: true,
		deadline: true}
})

// coded matches common HTTP and status error prefixes in provider errors.
const coded = `(?:error code:?\s*|status(?:\s*code)?:?\s*|http\s*)`

// rules maps error text patterns to normalized failure reasons in priority order. Each pattern compiles on first use, so a reason found
// early never compiles the later ones.
var rules = []struct {
	pattern func() *regexp.Regexp
	kind    string
}{
	{compiled(`(?i)authentication_error|invalid api key|did not accept the account|no access token|no llm provider configured|` +
		`missing config|no provider (?:is ready|named)|has no provider|` + coded + `(?:401|403)\b`), "auth"},
	{compiled(`(?i)` + coded + `402\b|out of funds|out of credit|quota|\bbalance\b|billing`), "quota"},
	{compiled(`(?i)` + coded + `429\b|rate.?limit|limiting requests|too many requests`), "rate_limit"},
	{compiled(`(?i)` + coded + `5\d{2}\b|server[ _]?error|overloaded|had an internal error`), "server"},
	{compiled(`(?i)context length|context_overflow|maximum context|context window|session is too long|` + coded + `413\b`),
		"context_overflow"},
	{compiled(`(?i)model .*(?:not found|does not exist)|model_not_found|does not have the model|` + coded + `404\b`),
		"model_not_found"},
	{compiled(`(?i)safety filter|content[ _]?filter|content[ _]policy`), "content_filter"},
	{compiled(`(?i)empty reply|empty response|empty_response`), "empty_response"},
	{compiled(`(?i)could not get an answer from|connection (?:refused|reset)|no such host|network is unreachable|i/o timeout|` +
		`tls handshake`), "network"},
	{compiled(`(?i)invalid_request|` + coded + `4\d{2}\b`), "invalid_request"},
}

// Reason returns cause if it is a known failure reason, or infers one from error text.
func Reason(cause, text string) string {
	if word := strings.TrimSpace(cause); kinds()[word] && word != unknown {
		return word
	}
	for _, rule := range rules {
		if rule.pattern().MatchString(text) {
			return rule.kind
		}
	}
	return unknown
}
