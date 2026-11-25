package monitoring

import (
	"regexp"
	"strings"
)

// Why something happened, as an event says it: one of a few words, never the text it was read from
type Cause string

const (
	// A key, token or password was refused, or none was given
	AuthFailed Cause = "auth_failed"
	// The other end asked for fewer requests
	RateLimited Cause = "rate_limited"
	// An answer did not come in time
	Timeout Cause = "timeout"
	// The other end could not be reached, or the connection broke
	NetworkError Cause = "network_error"
	// A setting is missing or holds what can't be used
	InvalidConfig Cause = "invalid_config"
	// It could not start
	StartupFailed Cause = "startup_failed"
	// The other end refused what was asked, other than for a key
	Refused Cause = "refused"
	// What was asked for is not there
	NotFound Cause = "not_found"
	// A disk is full, a file can't be written, or a store is held
	Disk Cause = "disk"
	// It was cut short, such as by a process that ended under it
	Interrupted Cause = "interrupted"
	// A fault of the code
	Panic Cause = "panic"
	// A person or a feature asked it to stop
	Stopped Cause = "stopped"
	// icebath stopped
	Shutdown Cause = "shutdown"
	// The answer came and said nothing
	EmptyResponse Cause = "empty_response"
	// None of the above
	Unknown Cause = "unknown"
)

// Every cause an event may give, in the order they are listed
var Causes = []string{string(AuthFailed), string(RateLimited), string(Timeout), string(NetworkError), string(InvalidConfig),
	string(StartupFailed), string(Refused), string(NotFound), string(Disk), string(Interrupted), string(Panic), string(Stopped),
	string(Shutdown), string(EmptyResponse), string(Unknown)}

// Words of a key refused, by word so that author or authority are not one
var refusedKey = regexp.MustCompile(`\b(?:authentication|authenticated|authenticate|authorization|authorized|authorize|unauthorized|` +
	`unauthenticated|forbidden|bearer|401|403)\b|\b(?:access|api|bot|refresh|app) (?:token|key)s?\b|\b(?:token|key|password|credentials?)` +
	` (?:is |was |were )?(?:wrong|invalid|expired|revoked|refused|rejected|not accepted)\b|\binvalid (?:token|key|password|credentials?)\b|` +
	`\bsigned out\b|\bnot signed in\b|\blog ?in (?:again|required)\b`)

// Each cause and the words that say it, tried in this order: the first that the text holds names the cause
var rules = []struct {
	cause Cause
	words []string
	match *regexp.Regexp
}{
	{cause: Panic, words: []string{"panic", "fault of the code", "failed with a fault", "nil pointer", "runtime error", "index out of range"}},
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
		"takes no writes", "can't be written", "could not be written", "database is locked", "database is full", "access is denied",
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

// The cause the text of an error or of what happened says, unknown when it names none of them, and none for no text. The text itself never
// leaves the function
func Classify(text string) Cause {
	text = strings.ToLower(strings.TrimSpace(text))
	if text == "" {
		return ""
	}
	for _, rule := range rules {
		if rule.match != nil && rule.match.MatchString(text) {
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
