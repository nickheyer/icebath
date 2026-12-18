package monitoring

import (
	"regexp"
	"strings"
)

// Cause is a fixed reason category for an event, never raw message text.
type Cause string

const (
	// Authentication failed due to a missing or rejected key, token, or password.
	AuthFailed Cause = "auth_failed"
	// Remote endpoint requested rate limiting.
	RateLimited Cause = "rate_limited"
	// Request timed out before receiving a response.
	Timeout Cause = "timeout"
	// Remote endpoint was unreachable or the connection dropped.
	NetworkError Cause = "network_error"
	// Configuration setting is missing or invalid.
	InvalidConfig Cause = "invalid_config"
	// Component failed to start.
	StartupFailed Cause = "startup_failed"
	// Remote endpoint rejected the request for a non-authentication reason.
	Refused Cause = "refused"
	// Requested resource does not exist.
	NotFound Cause = "not_found"
	// Disk is full, file is not writable, or storage is locked.
	Disk Cause = "disk"
	// Operation was canceled or interrupted by a terminating process.
	Interrupted Cause = "interrupted"
	// Runtime panic or code fault.
	Panic Cause = "panic"
	// Stopped by a user or feature.
	Stopped Cause = "stopped"
	// Process is shutting down.
	Shutdown Cause = "shutdown"
	// Remote endpoint returned an empty response.
	EmptyResponse Cause = "empty_response"
	// Unclassified cause.
	Unknown Cause = "unknown"
)

// Causes lists all valid event cause values in display order.
var Causes = []string{string(AuthFailed), string(RateLimited), string(Timeout), string(NetworkError), string(InvalidConfig),
	string(StartupFailed), string(Refused), string(NotFound), string(Disk), string(Interrupted), string(Panic), string(Stopped),
	string(Shutdown), string(EmptyResponse), string(Unknown)}

// refusedKey matches authentication failures using word boundaries to avoid false positives like "author" or "authority".
var refusedKey = lazyRegexp(`\b(?:authentication|authenticated|authenticate|authorization|authorized|authorize|unauthorized|` +
	`unauthenticated|forbidden|bearer|401|403)\b|\b(?:access|api|bot|refresh|app) (?:token|key)s?\b|\b(?:token|key|password|credentials?)` +
	` (?:is |was |were )?(?:wrong|invalid|expired|revoked|refused|rejected|not accepted)\b|\binvalid (?:token|key|password|credentials?)\b|` +
	`\bsigned out\b|\bnot signed in\b|\blog ?in (?:again|required)\b`)

// rules maps keyword and regex patterns to causes in priority order; the first match wins.
var rules = []struct {
	cause Cause
	words []string
	match func() *regexp.Regexp
}{
	{cause: Panic, words: []string{"panic", "crashed", "nil pointer", "runtime error", "index out of range"}},
	{cause: Shutdown, words: []string{"icebath stopped", "icebath stops", "shutdown", "shutting down", "sigterm", "sigint", "stop signal",
		"signal to end"}},
	{cause: AuthFailed, match: refusedKey},
	{cause: RateLimited, words: []string{"rate limit", "rate-limit", "ratelimit", "429", "quota", "too many requests", "throttl"}},
	{cause: Timeout, words: []string{"timeout", "timed out", "deadline exceeded", "did not connect within", "did not answer within",
		"took too long", "no answer within"}},
	{cause: NetworkError, words: []string{"network", "connection", "connect:", "dns", "no such host", "socket", "unreachable", "reset by peer",
		"broken pipe", "eof", "tls", "certificate", "x509", "handshake", "proxy", "dial tcp", "dial udp", "can't reach", "could not reach",
		"name resolution", "offline"}},
	{cause: Disk, words: []string{"no space left", "disk full", "disk is full", "read-only file system", "permission denied",
		"not writable", "can't be written", "could not be written", "database is locked", "database is full", "access is denied",
		"too many open files", "input/output error"}},
	{cause: NotFound, words: []string{"404", "not found", "no such", "does not exist", "doesn't exist", "is gone", "no longer exists"}},
	{cause: Refused, words: []string{"denied", "banned", "blocked", "not allowed", "rejected", "refused", "conflict", "409", "taken by",
		"another icebath"}},
	{cause: InvalidConfig, words: []string{"config", "setting", "missing", "invalid", "not set", "malformed", "can't parse", "could not parse",
		"unknown option", "set it up", "set up"}},
	{cause: StartupFailed, words: []string{"startup", "could not start", "can't start", "did not start", "failed to start"}},
	{cause: Interrupted, words: []string{"interrupt", "owner exited", "restarted", "cancelled", "canceled", "cut short", "killed"}},
	{cause: EmptyResponse, words: []string{"empty response", "empty answer", "without an answer", "no answer", "said nothing"}},
	{cause: Stopped, words: []string{"stopped", "asked to stop", "took it down", "taken down"}},
}

// Classify returns the Cause matching text, Unknown if no rule matches, or "" for empty input. Raw text never leaves this function.
func Classify(text string) Cause {
	text = strings.ToLower(strings.TrimSpace(text))
	if text == "" {
		return ""
	}
	for _, rule := range rules {
		if rule.match != nil && rule.match().MatchString(text) {
			return rule.cause
		}
		for _, word := range rule.words {
			if strings.Contains(text, word) {
				return rule.cause
			}
		}
	}
	return Unknown
}
