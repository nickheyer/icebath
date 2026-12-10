package transport

import (
	"regexp"
	"slices"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Lowercase substring patterns and error codes used by the failure classifier.
var (
	billing = []string{
		"insufficient credits", "insufficient_quota", "insufficient balance", "credit balance",
		"credits exhausted", "credits have been exhausted", "requires available credits",
		"account balance is too low", "no usable credits", "top up your credits", "payment required",
		"billing hard limit", "exceeded your current quota", "account is deactivated", "plan does not include",
		"out of extra usage", "out of funds", "run out of funds", "balance_depleted", "insufficient funds",
		"can only afford", "budget limit exceeded",
		"model_not_supported_on_free_tier", "not available on the free tier", "isn't available on the free tier",
		"hard billing limit",
	}
	// Daily or weekly quota windows treated as billing exhaustion unless a reset time is present.
	longQuotaWindow = []string{
		"tokens per day", "daily limit", "daily quota", "weekly usage limit", "weekly limit", "reached your session usage limit",
	}
	quotaWindow = slices.Concat(longQuotaWindow, []string{"quota exceeded", "quota_exceeded", "upgrade for higher limits"})
	// Account-level quota/spending walls on 403/404/429 or statusless errors.
	accountWall = slices.Concat(billing, quotaWindow, []string{
		"key limit exceeded", "spending limit", "budget limit", "requires a subscription", "upgrade for access",
	})
	wallWords         = slices.Concat(accountWall, []string{"quota", "billing", "free tier", "free-tier"})
	resourceExhausted = []string{"resource exhausted", "resource_exhausted", "resource-exhausted", "resourceexhausted"}
	wall403404        = slices.Concat(accountWall, resourceExhausted)
	// Billing phrases that may also appear in content-filter refusals, marking the verdict unverified.
	unverifiedBilling = []string{"out of extra usage"}
	billingCodes      = strs.Set(
		"insufficient_quota", "billing_not_active", "payment_required", "insufficient_credits",
		"no_usable_credits", "balance_depleted", "model_not_supported_on_free_tier",
		"member_spend_cap_exceeded", "terminal_quota_exhausted", "personal-team-blocked:spending-limit",
		"credit_balance_exhausted", "organization_spend_limit_exceeded",
		"organization_usage_limit_exceeded", "project_spend_limit_exceeded",
		"insufficient_credits_for_paid_model",
	)
	rateLimit = slices.Concat([]string{
		"rate limit", "rate_limit", "too many requests", "throttled", "requests per minute",
		"tokens per minute", "requests per day", "try again in", "please retry after",
	}, resourceExhausted, []string{
		"rate increased too quickly", "throttlingexception", "too many concurrent requests",
		"servicequotaexceededexception", "throttling",
	})
	// Rate-limit codes that rotate credentials without falling back to another model.
	rateLimitCodes = strs.Set("resource_exhausted", "throttled", "rate_limit_exceeded")
	overloaded     = []string{
		"overloaded", "temporarily overloaded", "service is temporarily overloaded",
		"service may be temporarily overloaded", "server is overloaded", "server overloaded",
		"server overload", "server_overload",
		"service overloaded", "service is overloaded", "upstream overloaded", "currently overloaded",
		"upstream model provider is temporarily unavailable. please try again in a moment.",
		"at capacity", "over capacity",
	}
	usageLimit          = []string{"usage limit", "quota", "limit exceeded", "key limit exceeded"}
	usageLimitTransient = []string{
		"try again", "retry", "resets at", "reset in", "resets in", "reset after", "available in",
		"wait", "requests remaining", "periodic", "window", "per minute", "per second",
	}
	payloadTooLarge = []string{
		"request entity too large", "payload too large", "error code: 413", "request_too_large",
		"request exceeds the maximum size",
	}
	imageTooLarge = []string{
		"image exceeds", "image too large", "image_too_large", "image size exceeds", "image dimensions exceed",
		"dimensions exceed max allowed size", "max allowed size: 8000", "media exceeds", "media too large",
		"patches after processing", "make sure your payload is below", "streamreadconstraints.getmaxstringlength",
	}
	imageCorrupt = []string{
		"invalid png image", "invalid jpeg image", "base64 string of provided image cannot be decoded",
		"downloaded response does not contain a valid jpg, png, webp, or ico image",
	}
	multimodalTool = []string{
		"text is not set", "tool message content must be a string", "tool content must be a string",
		"tool message must be a string", "expected string, got list", "expected string, got array",
		"tool_call.content must be string", "tool.content.str", "input should be a valid string",
		"chatcompletionrequesttoolmessagecontent",
	}
	memoryCeiling = []string{
		"memory guard", "memory limit exceeded", "memory_guard_tier", "dynamic ceiling",
		"memory ceiling", "available memory", "out of memory", "insufficient memory",
		"prefill would require", "predicted peak" + " would", "prefill safety cap", "metal_cap",
	}
	memoryCodes = strs.Set("prefill_memory_exceeded", "prefill_memory_aborted", "omlx_prefill_memory_exceeded")
	// Error codes that always indicate context overflow regardless of surrounding text.
	overflowCodes = strs.Set("context_length_exceeded", "context_window_exceeded")
	// TGI HTTP 422 context-overflow validation error substrings.
	tgiOverflow     = []string{"`inputs` tokens + `max_new_tokens`", "`inputs` must have less than"}
	contextOverflow = slices.Concat([]string{
		"context length", "context size", "maximum context", "token limit", "too many tokens",
		"reduce the length", "exceeds the limit", "context window", "prompt is too long",
		"prompt exceeds max length", "max_tokens", "maximum number of tokens",
		"exceeds the max_model_len", "max_model_len", "prompt length", "input is too long", "maximum model length",
		"context length exceeded", "truncating input", "slot context", "n_ctx_slot",
		"超过最大长度", "上下文长度", "tokens in request more than max tokens allowed",
		"max input token", "input token", "exceeds the maximum number of input tokens", "maximum allowed input length",
		"exceeds maximum input length",
	}, tgiOverflow, []string{"range of input length should be", "must be less than max_seq_len"})
	// Invalid-key phrases some providers return with HTTP 400 instead of 401.
	auth400 = []string{
		"incorrect api key provided", "api key not valid", "api_key_invalid", "no connected db", "no api key passed in",
	}
	// Google ErrorInfo reason indicating an invalid API key.
	keyInvalidReasons = strs.Set("API_KEY_INVALID")
	// Subscription-account model entitlement refusal substring.
	entitlementMarker = "model is not supported when using codex with a chatgpt account"
	// Substrings indicating a route or credential does not support the requested model.
	routeModelRejection = []string{
		"model is not supported", "model_not_supported", "does not support this model",
		"is not supported when using", "not supported with this", "not supported for this account",
	}
	modelNotFound = []string{
		"is not a valid model", "invalid model", "model not found", "model_not_found", "does not exist",
		"no such model", "unknown model", "unsupported model", "no endpoints found that support tool use",
		"is no longer free",
	}
	modelNotFoundCodes = strs.Set("model_not_found", "model_not_available", "invalid_model")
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
	validationCodes = strs.Set("unknown_parameter", "unsupported_parameter")
	// Error codes indicating invalid request format when returned with HTTP 5xx.
	validation5xxCodes = strs.Set("unknown_parameter", "unsupported_parameter", "invalid_request_error")
	// Rejection verbs paired with rejected parameter names.
	paramRejection = []string{"not supported", "unsupported", "unknown", "unrecognized"}
	// Phrases indicating a thinking block signature was invalidated by transcript edits.
	thinkingMutation = []string{"signature", "cannot be modified", "must remain" + " as they were"}
	policyBlocked    = []string{
		"no endpoints available matching your guardrail", "no endpoints available matching your data policy",
		"no endpoints found matching your data policy",
	}
	accountPolicyBlock   = []string{"blocked for a previous policy violation"}
	contentPolicyBlocked = []string{
		"flagged for possible cybersecurity risk", "trusted access for cyber",
		"violates our usage policies", "violates openai's usage policies", "your request was" + " flagged by",
		"prompt was flagged by our safety", "responses cannot be generated due to safety",
		"content_filter", "responsibleaipolicyviolation", "new_sensitive",
		"content exists risk", "data may contain inappropriate content", "data_inspection_failed",
	}
	// Prompt-injection guardrail refusal substrings.
	promptInjection = []string{"prompt injection patterns detected"}
	auth            = []string{
		"invalid api key", "invalid_api_key", "gateway_auth_failed", "authentication", "unauthorized",
		"error code: 401", "forbidden", "invalid token", "token expired", "token revoked", "access denied",
		"access token has been revoked", "failed to extract accountid from token",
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
	regionCodes   = strs.Set("unsupported_country_region_territory")
	regionBlocked = []string{
		"unsupported_country_region_territory", "country, region, or territory not supported",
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
	permissionTypes = strs.Set("permission_error", "permission_denied")
	// Gateway 403 error codes indicating temporary upstream unavailability.
	transient403Codes = strs.Set("upstream_unavailable")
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
	byteSubject = regexp2.MustCompile(`(?<!response )\b(?:(?:request ?size|(?:request )?(?:body|payload) size)(?: is)? `+
		`(?:exceed|too large|too big)|request body(?: is)? too large|(?:request )?payload(?: is)? too large|`+
		`\b(?:decoded|request) body exceeds \d+ bytes)`, regexp2.None)
	tokenCount = regexp2.MustCompile(`\btokens?\b`, regexp2.None)
	// Account-gating suffix pattern.
	gatingTail = regexp.MustCompile(`is not supported (?:when using|for) this account`)
	// Model reference immediately preceding gatingTail.
	gatedModel = regexp2.MustCompile(`(?:^|[^\w\s,]\s*)(?:(?:the|this|your|requested)\s+(?:`+modelID+`\s+)?model(?:\s+`+modelID+`)?|`+
		`model\s+`+modelID+`|`+modelID+`\s+model)\s+$`, regexp2.None)
	// Proxy-to-upstream connection failure pattern.
	upstreamConnect = regexp2.MustCompile(`\b(?:cannot|can't|could not|couldn't|unable to|failed to) connect to (?:the )?`+
		`(?:upstream|backend|host|server|origin|endpoint|deployment)\b`, regexp2.None)
)
