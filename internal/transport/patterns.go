package transport

import (
	"regexp"
	"slices"
	"sync"

	"github.com/dlclark/regexp2/v2"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Lowercase substring patterns and error codes the failure classifier matches on every route. Each is wording of the request formats or
// of HTTP itself; what one provider's servers alone say, its plugin declares as provider.Wording.
var (
	billing = []string{
		"insufficient credits", "insufficient_quota", "insufficient balance", "credit balance",
		"credits exhausted", "credits have been exhausted", "requires available credits",
		"account balance is too low", "top up your credits", "payment required",
		"billing hard limit", "exceeded your current quota", "account is deactivated", "plan does not include",
		"out of funds", "run out of funds", "balance_depleted", "insufficient funds",
	}
	// Daily or weekly quota windows treated as billing exhaustion unless a reset time is present.
	longQuotaWindow = []string{
		"tokens per day", "daily limit", "daily quota", "weekly usage limit", "weekly limit", "reached your session usage limit",
	}
	quotaWindow = sync.OnceValue(func() []string {
		return slices.Concat(longQuotaWindow, []string{"quota exceeded", "quota_exceeded", "upgrade for higher limits"})
	})
	// Account-level quota/spending walls on 403/404/429 or statusless errors.
	accountWall = sync.OnceValue(func() []string {
		return slices.Concat(billing, quotaWindow(), []string{
			"key limit exceeded", "spending limit", "budget limit", "requires a subscription", "upgrade for access",
		})
	})
	wallWords = sync.OnceValue(func() []string {
		return slices.Concat(accountWall(), []string{"quota", "billing", "free tier", "free-tier"})
	})
	resourceExhausted = []string{"resource exhausted", "resource_exhausted", "resource-exhausted", "resourceexhausted"}
	wall403404        = sync.OnceValue(func() []string { return slices.Concat(accountWall(), resourceExhausted) })
	billingCodes      = setOf("insufficient_quota", "billing_not_active", "payment_required", "insufficient_credits", "balance_depleted")
	// Wording that states a rate limit: what was refused, not how to come back.
	rateLimitStated = sync.OnceValue(func() []string {
		return slices.Concat([]string{
			"rate limit", "rate_limit", "too many requests", "throttled", "requests per minute",
			"tokens per minute", "requests per day",
		}, resourceExhausted, []string{"rate increased too quickly", "too many concurrent requests", "throttling"})
	})
	// A rate limit is also read from a stated wait, which an overloaded or failing service words the same way ("try again in a
	// moment"): enough to call a refusal a rate limit when nothing says otherwise, not enough to overrule what does.
	rateLimit = sync.OnceValue(func() []string {
		return slices.Concat(rateLimitStated(), []string{"try again in", "please retry after"})
	})
	// Rate-limit codes that rotate credentials without falling back to another model.
	rateLimitCodes = setOf("resource_exhausted", "throttled", "rate_limit_exceeded")
	// Phrases explicitly indicating service overload rather than generic retry advice. Errors that also state
	// a rate limit are classified as rateLimited so credentials rotate and reset timestamps are honored.
	overloaded = []string{
		"overloaded", "temporarily overloaded", "service is temporarily overloaded",
		"service may be temporarily overloaded", "server is overloaded", "server overloaded",
		"server overload", "server_overload",
		"service overloaded", "service is overloaded", "upstream overloaded", "currently overloaded", "at capacity", "over capacity",
		"model capacity", "no capacity", "insufficient capacity",
		"is saturated", "model saturated", "server saturated", "saturated, retry",
		"request shed", "load shed", "timed out in queue", "queue timeout", "queue is full", "queue full",
		"server busy", "service busy", "system is busy",
	}
	// Generic retry or high-demand phrases shared by rate limits, quotas, and bad requests. These never override
	// HTTP status codes or stronger signals: they only trigger overload as a last-resort message fallback (byMessage)
	// and mark usage limits as transient.
	overloadHints       = []string{"retry shortly", "try again shortly", "high demand", "traffic spike"}
	usageLimit          = []string{"usage limit", "quota", "limit exceeded", "key limit exceeded"}
	usageLimitTransient = []string{
		"try again", "retry", "resets at", "reset in", "resets in", "reset after", "available in",
		"wait", "requests remaining", "periodic", "window", "per minute", "per second", "high demand", "traffic spike",
	}
	payloadTooLarge = []string{
		"request entity too large", "payload too large", "error code: 413", "request_too_large",
		"request exceeds the maximum size",
	}
	imageTooLarge = []string{
		"image exceeds", "image too large", "image_too_large", "image size exceeds", "image dimensions exceed",
		"dimensions exceed max allowed size",
	}
	imageCorrupt   = []string{"base64 string of provided image cannot be decoded"}
	multimodalTool = []string{
		"tool message content must be a string", "tool content must be a string", "tool message must be a string",
		"expected string, got list", "expected string, got array", "input should be a valid string",
	}
	// Memory ceilings a self-hosted server reports in bytes when a prefill would not fit, never a token count.
	memoryCeiling = []string{"memory limit exceeded", "memory ceiling", "available memory", "out of memory", "insufficient memory"}
	// Error codes that always indicate context overflow regardless of surrounding text.
	overflowCodes   = setOf("context_length_exceeded", "context_window_exceeded")
	contextOverflow = []string{
		"context length", "context size", "maximum context", "token limit", "too many tokens",
		"reduce the length", "exceeds the limit", "context window", "prompt is too long",
		"prompt exceeds max length", "max_tokens", "maximum number of tokens",
		"prompt length", "input is too long", "maximum model length", "context length exceeded", "truncating input",
		"超过最大长度", "上下文长度", "tokens in request more than max tokens allowed",
		"max input token", "input token", "exceeds the maximum number of input tokens",
	}
	// Substrings indicating a route or credential does not support the requested model.
	routeModelRejection = []string{
		"model is not supported", "model_not_supported", "does not support this model",
		"is not supported when using", "not supported with this", "not supported for this account",
	}
	modelNotFound = []string{
		"is not a valid model", "invalid model", "model not found", "model_not_found", "does not exist",
		"no such model", "unknown model", "unsupported model",
	}
	modelNotFoundCodes = setOf("model_not_found", "model_not_available", "invalid_model")
	noUserQuery        = "no user query found"
	invalidBody        = []string{
		"must have non-empty content", "messages must have non-empty", "invalid_request_body",
		"text content blocks must be non-empty", "content field is required",
		"messages: at least one message is required", noUserQuery,
	}
	roleAlternation = []string{
		"roles must alternate", "role must alternate", "must alternate between",
		"consecutive user messages", "consecutive messages with the same role",
		"consecutive messages of the same role", "same role in a row", "multiple user messages in a row",
		"adjacent messages with the same role",
	}
	malformedArgs = []string{
		"invalid tool call arguments", "invalid tool_call arguments", "invalid tool_calls arguments",
		"invalid function call arguments", "invalid function_call arguments",
		"tool call arguments are invalid", "tool_call arguments are invalid",
		"function call arguments are invalid", "function_call arguments are invalid",
	}
	requestValidation = []string{
		"unknown parameter", "unsupported parameter", "unrecognized request argument",
		"invalid_request_error", "unknown_parameter", "unsupported_parameter",
	}
	validation400 = []string{
		"unknown parameter", "unsupported parameter", "unrecognized request argument", "unknown_parameter", "unsupported_parameter",
	}
	validationCodes = setOf("unknown_parameter", "unsupported_parameter")
	// Error codes indicating invalid request format when returned with HTTP 5xx.
	validation5xxCodes = setOf("unknown_parameter", "unsupported_parameter", "invalid_request_error")
	// Rejection verbs paired with rejected parameter names.
	paramRejection = []string{"not supported", "unsupported", "unknown", "unrecognized"}
	// Phrases indicating a thinking block signature was invalidated by transcript edits.
	thinkingMutation     = []string{"signature", "cannot be modified", "must remain" + " as they were"}
	contentPolicyBlocked = []string{
		"your request was" + " flagged by", "prompt was flagged by our safety", "responses cannot be generated due to safety",
		"content_filter",
	}
	auth = []string{
		"invalid api key", "invalid_api_key", "gateway_auth_failed", "authentication", "unauthorized",
		"error code: 401", "forbidden", "invalid token", "token expired", "token revoked", "access denied",
		"access token has been revoked",
	}
	emptyResponse = []string{
		"returned an empty response", "empty response despite retries", "provider returned an empty response",
		"model returning empty responses", "empty response stream",
	}
	timeoutMessages = []string{
		"timed out", "turn timed out", "request timed out", "deadline exceeded", "operation timed out", "upstream timed out",
	}
	connectionMessages = []string{
		"connection refused", "econnrefused", "no route to host", "network is unreachable", "network unreachable",
		"name or service not known", "temporary failure in name resolution", "nodename nor servname provided",
		"getaddrinfo failed", "getaddrinfo enotfound", "eai_again", "no such host",
		"fetch failed", "failed to fetch", "upstream connect error",
	}
	disconnects = []string{
		"server disconnected", "peer closed connection", "connection reset by peer", "connection was closed",
		"network connection lost", "unexpected eof", "incomplete chunked read",
	}
	// Premature stream close errors that are retryable and do not indicate oversized requests.
	prematureClose      = []string{"connection reset", "response ended prematurely"}
	certificateFailures = []string{
		"certificate verify failed", "certificate_verify_failed", "unable to get local issuer certificate",
		"self-signed certificate", "self signed certificate", "certificate has expired",
		"hostname mismatch, certificate is not valid", "unable to verify the first certificate",
		"x509: certificate signed by unknown authority", "x509: certificate has expired",
		"x509: certificate is valid", "tls: failed to verify certificate",
	}
	tlsTransient = []string{
		"bad record mac", "ssl alert", "tls alert", "ssl handshake failure", "tlsv1 alert", "sslv3 alert",
		"bad_record_mac", "ssl_alert", "tls_alert", "tls_alert_internal_error", "[ssl:",
	}
	// Firewall or CDN challenge/block pages returned before reaching the provider.
	upstreamBlocked = []string{
		"your request was blocked", "request blocked", "sorry, you have been blocked",
		"enable javascript and cookies to continue", "cdn-cgi/challenge-platform", "cf-browser-verification",
		"challenge-error-text", "__cf_chl", "cf-error-details", "attention required! | cloudflare",
		"unable to load site", "cloudflare ray id",
	}
	regionBlocked = []string{
		"country, region, or territory not supported",
		"not available in your country", "not available in your region", "not supported in your region",
		"user location is not supported", "region is not supported",
	}
	// Proxy upstream connection errors misreported with auth-like status codes.
	connectRefusal = []string{
		"all connection attempts failed", "connection refused", "connectionrefused", "econnrefused",
		"connection aborted", "connection reset by peer", "no route to host",
		"network is unreachable", "network unreachable",
	}
	// Error types indicating permission denial rather than billing exhaustion.
	permissionTypes = setOf("permission_error", "permission_denied")
	// Gateway 403 error codes indicating temporary upstream unavailability.
	transient403Codes = setOf("upstream_unavailable")
	// Relay wrapper text for unreadable upstream responses wrapped as 403 server_error.
	serverErrorWrapper = []string{"upstream request failed: [server_error]"}
	renderError        = []string{"error rendering", "rendering prompt", "jinja template", "jinja render"}
	resetFields        = []string{"resets_in_seconds", "resets_at", "reset_at", "retry_after"}
	// Substring emitted by the consecutive-stall circuit breaker.
	staleGiveup = "in a row, so icebath stopped retrying"
)

// Model ID pattern containing a digit, separator, or quote within 65 characters, excluding trailing colons.
const modelID = "(?=[^\\s,]{0,64}[\\d\\-:/.'\"`])(?>[^\\s,]{1,96})(?<!:)"

// Regex matchers for refusal classification on lowercase text.
var (
	// Request body byte-size limits, excluding response-size and parameter-length messages.
	byteSubject = compiled2(`(?<!response )\b(?:(?:request ?size|(?:request )?(?:body|payload) size)(?: is)? `+
		`(?:exceed|too large|too big)|request body(?: is)? too large|(?:request )?payload(?: is)? too large|`+
		`\b(?:decoded|request) body exceeds \d+ bytes)`, regexp2.None)
	tokenCount = compiled2(`\btokens?\b`, regexp2.None)
	// Account-gating suffix pattern.
	gatingTail = compiled(`is not supported (?:when using|for) this account`)
	// Model reference immediately preceding gatingTail.
	gatedModel = compiled2(`(?:^|[^\w\s,]\s*)(?:(?:the|this|your|requested)\s+(?:`+modelID+`\s+)?model(?:\s+`+modelID+`)?|`+
		`model\s+`+modelID+`|`+modelID+`\s+model)\s+$`, regexp2.None)
	// Proxy-to-upstream connection failure pattern.
	upstreamConnect = compiled2(`\b(?:cannot|can't|could not|couldn't|unable to|failed to) connect to (?:the )?`+
		`(?:upstream|backend|host|server|origin|endpoint|deployment)\b`, regexp2.None)
)

// compiled returns an accessor that compiles expr on first use and returns the same regexp on every call.
func compiled(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// compiled2 returns an accessor that compiles expr with opts on first use and returns the same regexp2 pattern on every call.
func compiled2(expr string, opts regexp2.RegexOptions) func() *regexp2.Regexp {
	return sync.OnceValue(func() *regexp2.Regexp { return regexp2.MustCompile(expr, opts) })
}

// eachWord returns an accessor that compiles expr(word) for every one of words on first use and returns the same patterns, in the
// order of words, on every call.
func eachWord(words []string, expr func(word string) string) func() []*regexp.Regexp {
	return sync.OnceValue(func() []*regexp.Regexp {
		out := make([]*regexp.Regexp, len(words))
		for i, word := range words {
			out[i] = regexp.MustCompile(expr(word))
		}
		return out
	})
}

// setOf returns an accessor that builds the lookup set of items on first use and returns the same set on every call.
func setOf(items ...string) func() map[string]bool {
	return sync.OnceValue(func() map[string]bool { return strs.Set(items...) })
}
