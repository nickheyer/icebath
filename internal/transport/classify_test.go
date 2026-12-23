package transport

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Remediation hint presets used in classifier assertions.
var (
	onlyRetry  = provider.Hints{Retry: true}
	shrink     = provider.Hints{Retry: true, Compress: true}
	moveOn     = provider.Hints{Rotate: true, Fallback: true}
	waitOrMove = provider.Hints{Retry: true, Rotate: true, Fallback: true}
	elsewhere  = provider.Hints{Fallback: true}
	noCure     = provider.Hints{}
)

// Test route used by classifier tests.
var acmeRoute = provider.Route{Provider: "acme", Model: "acme/fast-1", BaseURL: "https://api.acme.test/v1"}

// worded is a registry whose made-up kinds declare the error wording provider plugins declare for their own servers, so the classifier
// matches it through the fold every transport hands it.
var worded = func() *provider.Registry {
	registry := &provider.Registry{}
	registry.Register(wordedKinds{})
	return registry
}()

// wordedKinds declares, under made-up kinds, the wording the provider plugins declare.
type wordedKinds struct{}

func (wordedKinds) Specs() []provider.Spec {
	return []provider.Spec{{Name: "worded-a", Wording: []provider.Wording{
		{Reason: provider.ReasonContentPolicy, Phrases: []string{"flagged for possible cybersecurity risk", "trusted access for cyber",
			"violates our usage policies", "content exists risk", "data_inspection_failed", "new_sensitive", "responsibleaipolicyviolation"}},
		{Reason: provider.ReasonPolicyBlocked, Phrases: []string{"blocked for a previous policy violation",
			"no endpoints found matching your data policy"}},
		{Reason: provider.ReasonGuardrail, Phrases: []string{"prompt injection patterns detected"}},
		{Reason: provider.ReasonBilling, Phrases: []string{"budget limit exceeded", "can only afford", "hard billing limit"},
			Codes: []string{"credit_balance_exhausted", "organization_spend_limit_exceeded", "terminal_quota_exhausted"}},
		{Reason: provider.ReasonBilling, Phrases: []string{"out of extra usage"}, Unverified: true},
		{Reason: provider.ReasonRateLimit, Phrases: []string{"throttlingexception"}},
		{Reason: provider.ReasonOverloaded, Phrases: []string{"upstream model provider is temporarily unavailable. please try again in a moment.",
			"predicted peak" + " would", "prefill safety cap", "memory guard"}, Codes: []string{"prefill_memory_exceeded"}},
		{Reason: provider.ReasonContextOverflow, Phrases: []string{"n_ctx_slot", "slot context", "`inputs` tokens + `max_new_tokens`",
			"maximum allowed input length", "max_model_len"}},
		{Reason: provider.ReasonAuth, Phrases: []string{"api key not valid", "incorrect api key provided", "failed to extract accountid from token"},
			Details: []string{"API_KEY_INVALID"}},
		{Reason: provider.ReasonToolMedia, Phrases: []string{"text is not set"}},
		{Reason: provider.ReasonImageCorrupt, Phrases: []string{"invalid png image"}},
		{Reason: provider.ReasonImageTooLarge, Phrases: []string{"patches after processing"}},
		{Reason: provider.ReasonEntitlement, Phrases: []string{"model is not supported when using codex with a chatgpt account"}},
		{Reason: provider.ReasonModelNotFound, Phrases: []string{"no endpoints found that support tool use"}},
		{Reason: provider.ReasonGrammar, Phrases: []string{"error parsing grammar", "json-schema-to-grammar"}},
	}}, {Name: "worded-b", Wording: []provider.Wording{
		{Reason: provider.ReasonRegionBlocked, Phrases: []string{"unsupported_country_region_territory"},
			Codes: []string{"unsupported_country_region_territory"}},
	}}}
}

// answered classifies an HTTP error response from status, body, and headers.
func answered(status int, body string, header http.Header) *provider.APIError {
	return Refused{Route: acmeRoute, Model: "acme/fast-1", Kinds: worded}.HTTP(status, []byte(body), header)
}

// dropped classifies a transport-level error with no HTTP response.
func dropped(t *testing.T, err error) *provider.APIError {
	t.Helper()
	failure, ok := Refused{Route: acmeRoute, Model: "acme/fast-1", Kinds: worded}.Transport(context.Background(), err).(*provider.APIError)
	if !ok {
		t.Fatalf("expected *provider.APIError for %v", err)
	}
	return failure
}

// streamed classifies an in-stream error payload with no HTTP status.
func streamed(body map[string]any) *provider.APIError {
	return Refused{Route: acmeRoute, Model: "acme/fast-1", Kinds: worded}.Stream(&StreamError{Body: body})
}

// HTTP error responses map to the expected reasons and remediation hints.
func TestAnsweredRefusalsAreReadIntoTheirReasonAndCure(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		status int
		body   string
		header http.Header
		reason provider.Reason
		hints  provider.Hints
	}{
		{"bare 401", 401, "", nil, provider.ReasonAuth, moveOn},
		{"401 upstream connection failure", 401,
			`{"error":{"message":"Authentication Error, All connection attempts failed","type":"auth_error","code":"401"}}`, nil,
			provider.ReasonTimeout, onlyRetry},
		{"401 connect error naming host", 401, "Cannot connect to host api.acme.test:443", nil,
			provider.ReasonTimeout, onlyRetry},
		{"bare 403", 403, "", nil, provider.ReasonAuth, elsewhere},
		{"403 upstream_unavailable", 403,
			`{"error":{"message":"Upstream service temporarily unavailable. Please retry later.","type":"upstream_unavailable",` +
				`"code":"upstream_unavailable"}}`, nil, provider.ReasonOverloaded, onlyRetry},
		{"403 permission_error with billing code", 403,
			`{"error":{"message":"Combo \"acme-fast\" is not allowed for this API key","type":"permission_error","code":"insufficient_quota"}}`,
			nil, provider.ReasonPolicyBlocked, elsewhere},
		{"403 permission_error with quota message", 403,
			`{"error":{"message":"You exceeded your current quota, please check your plan and billing details","type":"permission_error",` +
				`"code":"insufficient_quota"}}`, nil, provider.ReasonBilling, moveOn},
		{"403 workspace reasoning policy", 403,
			`{"error":{"message":"Request not permitted","type":"permission_denied","code":"reasoning_effort_not_allowed"}}`, nil,
			provider.ReasonReasoningConfig, noCure},
		{"403 region code", 403,
			`{"error":{"message":"Request not permitted","type":"permission_denied","code":"unsupported_country_region_territory"}}`, nil,
			provider.ReasonRegionBlocked, elsewhere},
		{"403 budget limit", 403, `{"error":{"message":"Budget limit exceeded (monthly limit)","type":"permission_error"}}`, nil,
			provider.ReasonBilling, moveOn},
		{"403 region message", 403, "This service is not available in your region.", nil,
			provider.ReasonRegionBlocked, elsewhere},
		{"403 firewall block page", 403, "<html><h1>Sorry, you have been blocked</h1></html>", nil,
			provider.ReasonUpstreamBlocked, elsewhere},
		{"403 throttle with reset", 403, "HTTP 403 (reset after 2m)", nil, provider.ReasonRateLimit, waitOrMove},
		{"bare 402", 402, "", nil, provider.ReasonBilling, moveOn},
		{"402 unrecognized text", 402, "余额不足", nil, provider.ReasonBilling, moveOn},
		{"402 usage limit with reset", 402,
			`{"error":{"message":"Usage limit reached, try again in 5 minutes"}}`, nil, provider.ReasonRateLimit, waitOrMove},
		{"404 credits required", 404,
			`{"status":404,"message":"Model 'acme/big-1' requires available credits. Your account balance is too low to use paid models."}`,
			nil, provider.ReasonBilling, moveOn},
		{"404 model not found", 404, "model not found", nil, provider.ReasonModelNotFound, elsewhere},
		{"bare 404", 404, "", nil, provider.ReasonUnknown, onlyRetry},
		{"408 timeout", 408,
			`{"error":{"message":"Timed out reading request body. Try again, or use a smaller request size.","code":"user_request_timeout"}}`,
			nil, provider.ReasonTimeout, onlyRetry},
		{"413 payload too large", 413, "", nil, provider.ReasonPayloadTooLarge, shrink},
		{"bare 429", 429, "", nil, provider.ReasonRateLimit, waitOrMove},
		{"429 usage limit without reset", 429,
			`{"error":{"type":"usage_limit_reached","message":"Your account has reached its usage limit."}}`, nil, provider.ReasonBilling, moveOn},
		{"429 usage limit with resets_in_seconds", 429,
			`{"error":{"type":"usage_limit_reached","message":"Your account has reached its usage limit.","resets_in_seconds":3600}}`, nil,
			provider.ReasonRateLimit, waitOrMove},
		{"429 usage limit with resets_at", 429,
			`{"error":{"type":"usage_limit_reached","message":"Your account has reached its usage limit.","resets_at":"2099-08-24T10:00:00Z"}}`,
			nil, provider.ReasonRateLimit, waitOrMove},
		{"429 usage limit with Retry-After", 429,
			`{"error":{"type":"usage_limit_reached","message":"Your account has reached its usage limit."}}`,
			http.Header{"Retry-After": {"3600"}}, provider.ReasonRateLimit, waitOrMove},
		{"429 usage limit with X-Ratelimit-Reset", 429,
			`{"error":{"type":"usage_limit_reached","message":"Your account has reached its usage limit."}}`,
			http.Header{"X-Ratelimit-Reset": {"3600"}}, provider.ReasonRateLimit, waitOrMove},
		{"429 quota wall", 429, "Monthly quota reached.", nil, provider.ReasonBilling, moveOn},
		{"429 key limit", 429, "API key limit exceeded.", nil, provider.ReasonBilling, moveOn},
		{"429 insufficient credits", 429, "Insufficient credits remaining.", nil, provider.ReasonBilling, moveOn},
		{"429 hard billing limit", 429, "hard billing limit reached for this key", nil, provider.ReasonBilling, moveOn},
		{"429 spend limit code", 429, `{"error":{"code":"organization_spend_limit_exceeded","message":"request rejected"}}`, nil,
			provider.ReasonBilling, moveOn},
		{"429 terminal quota code", 429, `{"error":{"code":"terminal_quota_exhausted","message":"request failed"}}`, nil,
			provider.ReasonBilling, moveOn},
		{"429 rate limit phrase", 429, "Rate limit exceeded, please slow down.", nil, provider.ReasonRateLimit, waitOrMove},
		{"429 too many requests with retry shortly", 429, "Too many requests, please try again shortly.",
			http.Header{"X-Ratelimit-Reset-Requests": {"7s"}}, provider.ReasonRateLimit, waitOrMove},
		{"429 high demand retry shortly", 429, "We are experiencing high demand. Retry shortly.", nil,
			provider.ReasonRateLimit, waitOrMove},
		{"429 overloaded with rate limit exceeded", 429, "Server overloaded, rate limit exceeded", nil,
			provider.ReasonRateLimit, waitOrMove},
		{"429 overloaded with rate_limit_exceeded code", 429,
			`{"error":{"code":"rate_limit_exceeded","message":"server is overloaded"}}`, nil,
			provider.ReasonRateLimit, waitOrMove},
		{"429 usage limit during high demand", 429, "Your account has reached its usage limit during high demand.", nil,
			provider.ReasonRateLimit, waitOrMove},
		{"429 weekly limit with reset", 429, "Weekly usage limit reached. Resets in 6hr 29min.", nil,
			provider.ReasonRateLimit, waitOrMove},
		{"429 weekly limit without reset", 429, "Weekly usage limit reached.", nil, provider.ReasonBilling, moveOn},
		{"429 usage limit available later", 429, "usage limit reached, available in 42 minutes", nil, provider.ReasonRateLimit,
			waitOrMove},
		{"429 temporarily overloaded", 429, "The service may be temporarily overloaded, please try again later", nil,
			provider.ReasonOverloaded, onlyRetry},
		{"429 server overload", 429,
			`{"error":{"message":"server overload, please try again later","type":"server_overload"}}`, nil, provider.ReasonOverloaded, onlyRetry},
		{"429 upstream outage", 429,
			"Upstream model provider is temporarily unavailable. Please try again in a moment.", nil, provider.ReasonOverloaded, onlyRetry},
		{"429 model saturated queue shed", 429,
			`{"error":{"message":"model acme/fast-1 is saturated, retry shortly: request shed: request timed out in queue"}}`, nil,
			provider.ReasonOverloaded, onlyRetry},
		{"503 queue timeout shed", 503,
			`{"error":{"message":"request shed: request timed out in queue"}}`, nil, provider.ReasonOverloaded, onlyRetry},
		{"429 aggregator upstream rate limit", 429,
			`{"error":{"message":"Provider returned error","code":429,"metadata":{"provider_name":"Upstream-A",` +
				`"raw":"{\"error\":{\"message\":\"Rate limit exceeded\"}}"}}}`, nil,
			provider.ReasonUpstreamRateLimit, provider.Hints{Retry: true, Fallback: true}},
		{"429 long context extra usage", 429,
			"Extra usage is required for long context requests over 200k tokens", nil, provider.ReasonLongContextTier, shrink},
		{"500 internal error", 500, "Internal Server Error", nil, provider.ReasonServerError, onlyRetry},
		{"502 bad gateway", 502, "Bad Gateway", nil, provider.ReasonServerError, onlyRetry},
		{"500 unknown parameter", 500,
			`{"error":{"message":"Unknown parameter: 'frequency_penalty'","code":"unknown_parameter"}}`, nil, provider.ReasonFormat, elsewhere},
		{"502 injected unsupported parameter", 502,
			`{"error":{"message":"Unsupported parameter: prompt_cache_retention","code":"invalid_parameter"}}`, nil,
			provider.ReasonServerError, onlyRetry},
		{"500 memory ceiling", 500, "predicted peak would exceed prefill safety cap 77.8GB. Reduce context length.", nil,
			provider.ReasonOverloaded, onlyRetry},
		{"500 context overflow", 500, "the prompt exceeds the context size of the slot (n_ctx_slot = 8192)", nil,
			provider.ReasonContextOverflow, shrink},
		{"503 overloaded", 503, "Service Unavailable", nil, provider.ReasonOverloaded, onlyRetry},
		{"529 overloaded", 529, "", nil, provider.ReasonOverloaded, onlyRetry},
		{"503 context overflow", 503, "This model's maximum context length is 8192 tokens.", nil,
			provider.ReasonContextOverflow, shrink},
		{"503 empty response", 503, "The provider returned an empty response despite retries.", nil,
			provider.ReasonServerError, onlyRetry},
		{"422 context overflow", 422, "Input validation error: `inputs` tokens + `max_new_tokens` must be <= 4096", nil,
			provider.ReasonContextOverflow, shrink},
		{"422 validation error", 422, `{"detail":[{"type":"missing","loc":["body","model"],"msg":"Field required"}]}`,
			nil, provider.ReasonFormat, elsewhere},
		{"other 4xx", 409, "Conflict", nil, provider.ReasonFormat, elsewhere},
		{"other 5xx", 504, "Gateway Timeout", nil, provider.ReasonServerError, onlyRetry},
		{"bare 400", 400, "Bad Request", nil, provider.ReasonFormat, elsewhere},
		{"400 context overflow", 400,
			"This model's maximum context length is 200000 tokens. However, your messages resulted in 250000 tokens.", nil,
			provider.ReasonContextOverflow, shrink},
		{"400 overflow code", 400, `{"error":{"message":"Request failed.","code":"context_length_exceeded"}}`, nil,
			provider.ReasonContextOverflow, shrink},
		{"400 max tokens exceeded", 400,
			`{"error":{"code":"1210","message":"tokens in request more than max tokens allowed"}}`, nil, provider.ReasonContextOverflow, shrink},
		{"400 memory guard", 400,
			"Prefill memory guard rejected request: Prefill would require ~13.87 GB peak, dynamic ceiling is 13.50 GB. Reduce context length.",
			nil, provider.ReasonOverloaded, onlyRetry},
		{"400 memory code", 400,
			`{"error":{"message":"Request failed.","code":"prefill_memory_exceeded"}}`, nil, provider.ReasonOverloaded, onlyRetry},
		{"400 unsupported parameter", 400,
			`{"error":{"message":"Unsupported parameter: 'max_tokens' is not supported with this model.","param":"max_tokens",` +
				`"code":"unsupported_parameter"}}`, nil, provider.ReasonFormat, elsewhere},
		{"400 empty message content", 400,
			`{"errorMessage":"The provided request body is invalid: acme messages.208: all messages must have non-empty content",` +
				`"errorCode":"INVALID_REQUEST_BODY","errorArgs":{"reason":"acme messages.208"}}`, nil, provider.ReasonFormat, elsewhere},
		{"400 no user query", 400, "No user query found in messages", nil, provider.ReasonFormat, elsewhere},
		{"400 template error for missing user query", 400,
			"Unable to generate parser for this template. Automatic parser generation failed: raise_exception('No user query found in messages')",
			nil, provider.ReasonFormat, elsewhere},
		{"400 grammar error", 400,
			"Unable to generate parser for this template. Automatic parser generation failed: error parsing grammar", nil,
			provider.ReasonGrammar, onlyRetry},
		{"400 lookaround schema error", 400,
			"Invalid JSON schema: regex lookaround is not supported. Found at $.properties.email.pattern.", nil, provider.ReasonGrammar, onlyRetry},
		{"400 mandatory reasoning", 400,
			"This request is not valid. Additional info: Reasoning is mandatory for this endpoint and cannot be disabled.", nil,
			provider.ReasonReasoningMandatory, onlyRetry},
		{"400 unrecognized reasoning_effort", 400, "Unrecognized request argument supplied: reasoning_effort", nil,
			provider.ReasonReasoningMandatory, onlyRetry},
		{"400 invalid reasoning_effort level", 400,
			`{"error":{"message":"'reasoning_effort' must be one of: 'minimal', 'low', 'medium', 'high'","code":"invalid_parameter_error"}}`, nil,
			provider.ReasonReasoningMandatory, onlyRetry},
		{"400 structured reasoning param", 400,
			`{"error":{"param":"reasoning.effort","error_code":"invalid_reasoning_effort","retryable":false}}`, nil,
			provider.ReasonReasoningMandatory, onlyRetry},
		{"400 model entitlement", 400,
			"The model acme-model-c is not supported when using this account", nil, provider.ReasonEntitlement, moveOn},
		{"400 model entitlement with thinking suffix", 400,
			"The model acme-model-c-thinking is not supported when using this account", nil, provider.ReasonEntitlement, moveOn},
		{"400 invalid encrypted content case-insensitive", 400,
			`{"error":{"code":"Invalid_Encrypted_Content","message":"Bad request"}}`, nil, provider.ReasonEncrypted, onlyRetry},
		{"400 thinking signature invalid", 400,
			`{"error":{"code":"thinking_signature_invalid","message":"The reasoning signature is no longer valid."}}`, nil,
			provider.ReasonEncrypted, onlyRetry},
		{"400 conflicting continuation identities", 400,
			`{"error":{"message":"Conflicting authenticated continuation identities.","type":"invalid_request_error","code":"invalid_value"}}`,
			nil, provider.ReasonEncrypted, onlyRetry},
		{"400 invalid thinking block signature", 400,
			`{"error":{"type":"invalid_request_error","message":"messages.1.content.0: Invalid signature in thinking block"}}`, nil,
			provider.ReasonThinkingSignature, onlyRetry},
		{"400 server-injected parameter", 400,
			`{"error":{"message":"prompt_cache_retention is not supported on this model","type":"invalid_request_error",` +
				`"param":"prompt_cache_retention","code":"invalid_parameter"}}`, nil, provider.ReasonServerError, onlyRetry},
		{"400 malformed tool call arguments", 400,
			"invalid tool call arguments: expected a JSON object", nil, provider.ReasonFormat, noCure},
		{"400 role alternation", 400, "Conversation roles must alternate user/assistant/user/assistant", nil,
			provider.ReasonRoleAlternation, elsewhere},
		{"400 invalid API key", 400,
			`{"error":{"code":400,"message":"API key not valid. Please pass a valid API key.","status":"INVALID_ARGUMENT"}}`, nil,
			provider.ReasonAuth, moveOn},
		{"400 ErrorInfo invalid API key", 400,
			`{"error":{"code":400,"message":"Bad Request","status":"INVALID_ARGUMENT","details":[{"reason":"API_KEY_INVALID"}]}}`, nil,
			provider.ReasonAuth, moveOn},
		{"400 aggregator upstream auth error", 400,
			`{"error":{"message":"Provider returned error","code":400,"metadata":{"provider_name":"Upstream-A",` +
				`"raw":"{\"error\":{\"message\":\"Incorrect API key provided\"}}"}}}`, nil, provider.ReasonFormat, elsewhere},
		{"400 rate limit", 400, `{"error":{"message":"rate limit exceeded on this model"}}`, nil, provider.ReasonRateLimit, waitOrMove},
		{"400 upstream rate increase", 400,
			"Upstream error from Acme: Request rate increased too quickly. Please adjust your client logic.", nil,
			provider.ReasonRateLimit, waitOrMove},
		{"400 low credit balance", 400, `{"error":{"type":"invalid_request_error","message":"Your credit balance is too low to access the API."}}`,
			nil, provider.ReasonBilling, moveOn},
		{"400 content filter", 400, `{"error":{"message":"Content Exists Risk","type":"AI_APICallError"}}`, nil,
			provider.ReasonContentPolicy, elsewhere},
		{"400 tool result media error", 400,
			"Error code: 400 - {'error': {'code': '400', 'message': 'Param Incorrect', 'param': 'text is not set', 'type': ''}}", nil,
			provider.ReasonToolMedia, onlyRetry},
		{"400 corrupt image", 400, "Invalid PNG image.", nil, provider.ReasonImageCorrupt, onlyRetry},
		{"400 image too large", 400, "image exceeds 5 MB maximum: 7340032 bytes > 5242880 bytes", nil,
			provider.ReasonImageTooLarge, onlyRetry},
		{"400 data policy denied", 400, `{"error":{"code":"data_policy_denied","message":"No model serves this data use."}}`, nil,
			provider.ReasonDataPolicy, noCure},
		{"400 prompt injection guardrail", 400, `{"error":{"message":"Request blocked: prompt injection patterns detected"}}`, nil,
			provider.ReasonGuardrail, elsewhere},
		{"400 content length exceeded", 400,
			"Server received a request which exceeds maximum allowed content length. RequestSize(bytes): 34021227, Limit(bytes): 33554432.",
			nil, provider.ReasonPayloadTooLarge, shrink},
		{"400 request body size limit", 400, "Request body size exceeds the maximum allowed limit", nil, provider.ReasonPayloadTooLarge, shrink},
		{"400 Content-Length cap", 400, "Content-Length exceeds the maximum allowed request size", nil, provider.ReasonPayloadTooLarge, shrink},
		{"400 body too large with shape code", 400,
			`{"code":400,"reason":"INVALID_REQUEST_BODY","message":"request body too large, must be less than 20MB"}`, nil,
			provider.ReasonPayloadTooLarge, shrink},
		{"400 request size limit in msg field", 400,
			`{"code":1214,"msg":"Request size exceeds the limit of {0}","success":false}`, nil, provider.ReasonPayloadTooLarge, shrink},
		{"400 decoded body byte cap", 400,
			"Upstream request failed: [invalid_request_error] decoded body exceeds 50331648 bytes (request_id: 01KB7Z3)", nil,
			provider.ReasonPayloadTooLarge, shrink},
		{"400 tool description length", 400,
			`{"error":{"message":"tools[0].description content length exceeds maximum allowed","type":"invalid_request_error","param":null,` +
				`"code":null}}`, nil, provider.ReasonFormat, elsewhere},
		{"400 response body size", 400, "response body size exceeds the maximum allowed", nil, provider.ReasonFormat,
			elsewhere},
		{"400 token cap phrased as body size", 400, "Request body too large for acme-4 model. Max size: 8000 tokens.", nil,
			provider.ReasonFormat, elsewhere},
		{"400 page size parameter", 400, "request size parameter page_size exceeds the maximum of 100", nil,
			provider.ReasonFormat, elsewhere},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			failure := answered(c.status, c.body, c.header)
			if failure.Reason != c.reason || failure.Hints != c.hints {
				t.Errorf("got %s %+v, want %s %+v (%s)", failure.Reason, failure.Hints, c.reason, c.hints, failure.Message)
			}
			if failure.Kind != c.reason.Kind() {
				t.Errorf("kind %s, want %s", failure.Kind, c.reason.Kind())
			}
			if failure.StatusCode != c.status {
				t.Errorf("status %d, want %d", failure.StatusCode, c.status)
			}
		})
	}
}

// Sent parameters rejected by the provider trigger fallback, whereas server-injected parameters trigger retry.
func TestAParameterTheRequestCarriedIsItsOwnFault(t *testing.T) {
	t.Parallel()
	body := []byte(`{"error":{"message":"prompt_cache_retention is not supported on this model","type":"invalid_request_error",` +
		`"param":"prompt_cache_retention","code":"invalid_parameter"}}`)
	added := Refused{Route: acmeRoute, Model: "acme/fast-1", Sent: map[string]any{"model": "acme/fast-1"}}.HTTP(400, body, nil)
	if added.Reason != provider.ReasonServerError || !added.Retryable() {
		t.Errorf("unrequested parameter classified as %s, retry=%v", added.Reason, added.Retryable())
	}
	carried := Refused{Route: acmeRoute, Model: "acme/fast-1", Sent: map[string]any{"prompt_cache_retention": "24h"}}.HTTP(400, body, nil)
	if carried.Reason != provider.ReasonFormat || carried.Retryable() || !carried.FallsBack() {
		t.Errorf("requested parameter classified as %s, retry=%v, fallback=%v", carried.Reason, carried.Retryable(), carried.FallsBack())
	}
}

// Transport errors and stream errors map to the expected reasons and remediation hints.
func TestFailuresWithNoStatusAreReadIntoTheirReasonAndCure(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		err    error
		reason provider.Reason
		hints  provider.Hints
	}{
		{"connection refused", errors.New("connect ECONNREFUSED 127.0.0.1:11434"), provider.ReasonTimeout, onlyRetry},
		{"DNS resolution failure", errors.New("[Errno -3] Temporary failure in name resolution"), provider.ReasonTimeout, onlyRetry},
		{"fetch failure", errors.New("TypeError: Failed to fetch"), provider.ReasonTimeout, onlyRetry},
		{"proxy reset before headers", errors.New("upstream connect error or disconnect/reset before headers"), provider.ReasonTimeout,
			onlyRetry},
		{"TCP dial refused", &url.Error{Op: "Post", URL: "https://api.acme.test/v1", Err: &net.OpError{Op: "dial", Net: "tcp",
			Err: errors.New("connect: connection refused")}}, provider.ReasonTimeout, onlyRetry},
		{"context deadline exceeded", &url.Error{Op: "Post", URL: "https://api.acme.test/v1", Err: context.DeadlineExceeded}, provider.ReasonTimeout, onlyRetry},
		{"server closed before response", &url.Error{Op: "Post", URL: "https://api.acme.test/v1", Err: io.EOF},
			provider.ReasonTimeout, onlyRetry},
		{"peer closed mid-body", errors.New("peer closed connection without sending complete message body (incomplete chunked read)"),
			provider.ReasonTimeout, onlyRetry},
		{"server disconnected", errors.New("Server disconnected without sending a response"), provider.ReasonTimeout, onlyRetry},
		{"connection reset by peer", errors.New("Connection reset by peer"), provider.ReasonTimeout, onlyRetry},
		{"response ended prematurely", errors.New("response ended prematurely"), provider.ReasonTimeout, onlyRetry},
		{"transient TLS alert", errors.New("[SSL: BAD_RECORD_MAC] sslv3 alert bad record mac (_ssl.c:2580)"), provider.ReasonTimeout, onlyRetry},
		{"unknown certificate authority", &url.Error{Op: "Post", URL: "https://api.acme.test/v1",
			Err: x509.UnknownAuthorityError{}}, provider.ReasonCertificate, elsewhere},
		{"certificate verification error text", errors.New("[SSL: CERTIFICATE_VERIFY_FAILED] certificate verify failed: unable to get local " +
			"issuer certificate"), provider.ReasonCertificate, elsewhere},
		{"stale-response breaker fallback",
			errors.New("The provider returned no response 6 times in a row, so icebath stopped retrying. Switch models or start a new session."),
			provider.ReasonTimeout, elsewhere},
		{"throttle naming tokens", errors.New("Throttling error: Too many tokens, please wait before trying again."),
			provider.ReasonRateLimit, waitOrMove},
		{"too many tokens overflow", errors.New("Too many tokens"), provider.ReasonContextOverflow, shrink},
		{"input length exceeded", errors.New("Input length 131393 exceeds the maximum allowed input length of 131040 tokens."),
			provider.ReasonContextOverflow, shrink},
		{"request_too_large error", errors.New(`{"error":{"type":"request_too_large","message":"Request exceeds the maximum size"}}`),
			provider.ReasonPayloadTooLarge, shrink},
		{"statusless content length cap", errors.New("Server received a request which exceeds maximum allowed content length. " +
			"RequestSize(bytes): 34021227, Limit(bytes): 33554432."), provider.ReasonPayloadTooLarge, shrink},
		{"statusless overload", errors.New("API error: Overloaded - the service is temporarily overloaded"), provider.ReasonOverloaded,
			onlyRetry},
		{"statusless high demand retry shortly", errors.New("high demand, retry shortly"), provider.ReasonOverloaded,
			onlyRetry},
		{"statusless too many requests try again shortly", errors.New("Too many requests, try again shortly"),
			provider.ReasonRateLimit, waitOrMove},
		{"statusless prompt too long try again shortly", errors.New("prompt is too long, try again shortly"),
			provider.ReasonContextOverflow, shrink},
		{"statusless declared wording with retry shortly", errors.New("unsupported_country_region_territory, retry shortly"),
			provider.ReasonRegionBlocked, elsewhere},
		{"statusless RESOURCE_EXHAUSTED", errors.New("RESOURCE_EXHAUSTED: Worker local total request limit reached (32/32)"),
			provider.ReasonRateLimit, waitOrMove},
		{"statusless memory limit", errors.New("process memory limit exceeded: predicted peak would require ~78.57 GB."),
			provider.ReasonOverloaded, onlyRetry},
		{"token missing accountId", errors.New("Failed to extract accountId from token"), provider.ReasonAuth, moveOn},
		{"statusless content policy", errors.New("This content was flagged for possible cybersecurity risk. If this seems wrong, " +
			"try rephrasing your request."), provider.ReasonContentPolicy, elsewhere},
		{"template render failure", errors.New("Error rendering prompt with jinja template: unexpected end"), provider.ReasonFormat,
			elsewhere},
		{"cancelled context", context.Canceled, provider.ReasonCancelled, noCure},
		{"unrecognized error", errors.New("something exploded"), provider.ReasonUnknown, onlyRetry},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			failure := dropped(t, c.err)
			if failure.Reason != c.reason || failure.Hints != c.hints || failure.StatusCode != 0 {
				t.Errorf("got %d %s %+v, want %s %+v (%s)", failure.StatusCode, failure.Reason, failure.Hints, c.reason, c.hints,
					failure.Message)
			}
		})
	}
	streams := []struct {
		name   string
		body   map[string]any
		status int
		reason provider.Reason
		hints  provider.Hints
	}{
		{"stream billing code", map[string]any{"error": map[string]any{"code": "credit_balance_exhausted",
			"message": "request rejected"}}, 0, provider.ReasonBilling, moveOn},
		{"stream rate limit code", map[string]any{"error": map[string]any{"code": "rate_limit_exceeded"}}, 0,
			provider.ReasonRateLimit, provider.Hints{Retry: true, Rotate: true}},
		{"non-JSON frame validation error", map[string]any{"error": map[string]any{"code": CodeNotJSON,
			"message": "request validation failed: unsupported reasoning_effort"}}, 0, provider.ReasonFormat, elsewhere},
		{"non-JSON frame opaque data", map[string]any{"error": map[string]any{"code": CodeNotJSON,
			"message": "upstream sent opaque plain-text stream data"}}, 0, provider.ReasonUnknown, onlyRetry},
		{"stream prompt blocked", map[string]any{"error": map[string]any{"code": CodePromptBlocked, "message": "SAFETY"}}, 0,
			provider.ReasonContentPolicy, elsewhere},
		{"stream error with body status", map[string]any{"error": map[string]any{"code": 503.0, "status": "UNAVAILABLE",
			"message": "Service unavailable."}}, 503, provider.ReasonOverloaded, onlyRetry},
		{"stream saturation queue shed", map[string]any{"error": map[string]any{
			"message": "model acme/fast-1 is saturated, retry shortly: request shed: request timed out in queue"}}, 0,
			provider.ReasonOverloaded, onlyRetry},
		{"stream error with 403 ban", map[string]any{"error": map[string]any{"code": 403.0,
			"message": "Your account has been banned by the upstream provider", "metadata": map[string]any{"provider_name": "acme"}}}, 403,
			provider.ReasonAuth, elsewhere},
		{"unmapped code without spec", map[string]any{"error": map[string]any{"code": "UNAVAILABLE"}}, 0,
			provider.ReasonUnknown, onlyRetry},
	}
	for _, c := range streams {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			failure := streamed(c.body)
			if failure.Reason != c.reason || failure.Hints != c.hints || failure.StatusCode != c.status {
				t.Errorf("got %d %s %+v, want %d %s %+v", failure.StatusCode, failure.Reason, failure.Hints, c.status, c.reason, c.hints)
			}
		})
	}
}

// Provider spec error codes map case-insensitively to their configured reasons.
func TestAKindsOwnCodesDecideItsRefusals(t *testing.T) {
	t.Parallel()
	refused := Refused{Route: acmeRoute, Model: "acme/fast-1", Spec: provider.Spec{Codes: map[string]provider.Reason{
		"UNAVAILABLE": provider.ReasonOverloaded, "api_error": provider.ReasonServerError}}}
	for code, want := range map[string]provider.Reason{"UNAVAILABLE": provider.ReasonOverloaded, "unavailable": provider.ReasonOverloaded,
		"API_ERROR": provider.ReasonServerError} {
		failure := refused.Stream(&StreamError{Body: map[string]any{"error": map[string]any{"code": code}}})
		if failure.Reason != want || failure.Hints != onlyRetry {
			t.Errorf("%s mapped to %s %+v", code, failure.Reason, failure.Hints)
		}
	}
}

// Classifier extracts secondary metadata: unverified billing, spent quota, quota windows, and aggregator upstream names.
func TestTheFactsBesideTheVerdict(t *testing.T) {
	t.Parallel()
	extra := answered(400, `{"error":{"type":"invalid_request_error","message":"You're out of extra usage. Add more at `+
		`example.test/settings/usage and keep going."}}`, nil)
	if extra.Reason != provider.ReasonBilling || extra.Hints != moveOn || !extra.Unverified {
		t.Errorf("extra-usage message classified as %s %+v, unverified=%v", extra.Reason, extra.Hints, extra.Unverified)
	}
	if plain := answered(400, `{"error":{"message":"Your credit balance is too low to access the API."}}`, nil); plain.Unverified {
		t.Error("standard billing message should not be marked unverified")
	}
	if bare := dropped(t, errors.New("You're out of extra usage. Add more at example.test/settings/usage and keep going.")); bare.Reason !=
		provider.ReasonBilling || !bare.Unverified {
		t.Errorf("statusless extra-usage error classified as %s, unverified=%v", bare.Reason, bare.Unverified)
	}
	cases := []struct {
		name          string
		failure       *provider.APIError
		spent, window bool
		reason        provider.Reason
		upstream      string
	}{
		{"quota wall marks spent", answered(429, "Monthly quota reached.", nil), true, false, provider.ReasonBilling, ""},
		{"rate limit phrase does not mark spent", answered(429, "Rate limit exceeded, please slow down.", nil), false, false,
			provider.ReasonRateLimit, ""},
		{"overload does not mark spent", answered(429, "The service may be temporarily overloaded, please try again later", nil), false, false,
			provider.ReasonOverloaded, ""},
		{"weekly limit with reset marks quota window", answered(429, "Weekly usage limit reached. Resets in 6hr 29min.", nil), true, true,
			provider.ReasonRateLimit, ""},
		{"daily limit without reset marks quota window", answered(403, "You have hit your daily limit for this key.", nil), true, true,
			provider.ReasonBilling, ""},
		{"statusless quota exceeded marks quota window",
			dropped(t, errors.New("Quota exceeded for metric generate_requests_per_model_per_day")), true, true, provider.ReasonBilling, ""},
		{"aggregator upstream limit does not bench key", answered(429, `{"error":{"message":"Provider returned error","code":429,`+
			`"metadata":{"provider_name":"Upstream-A","raw":"{\"error\":{\"message\":\"quota exceeded for today\"}}"}}}`, nil), false, false,
			provider.ReasonUpstreamRateLimit, "Upstream-A"},
	}
	for _, c := range cases {
		f := c.failure
		if f.Spent != c.spent || f.QuotaWindow != c.window || f.Reason != c.reason || f.Upstream != c.upstream {
			t.Errorf("%s: %s spent=%v window=%v upstream=%q", c.name, f.Reason, f.Spent, f.QuotaWindow, f.Upstream)
		}
	}
	if f := answered(400, "Daily quota of the free tier: request blocked for format.", nil); f.QuotaWindow {
		t.Error("HTTP 400 should not be marked as a quota window")
	}
}

// RetryAfter and Window reflect body resets, Retry-After headers, text resets, and Anthropic unified plan windows.
func TestTheWaitARefusalStates(t *testing.T) {
	t.Parallel()
	// Epoch-second timestamps round down, so RetryAfter cannot exceed want or lag by more than elapsed time plus one second.
	start := time.Now()
	near := func(got, want time.Duration) bool { return got <= want && got >= want-time.Since(start)-time.Second }
	resetAt := strconv.FormatInt(time.Now().Add(3*time.Hour).Unix(), 10)
	plan := func(status, claim string) http.Header {
		header := http.Header{}
		header.Set("Retry-After", "60")
		header.Set(unifiedStatus, status)
		header.Set(unifiedClaim, claim)
		header.Set(unifiedReset, resetAt)
		return header
	}
	cases := []struct {
		name   string
		status int
		body   string
		header http.Header
		wait   time.Duration
		window string
	}{
		{"resets_in_seconds in body", 429, `{"error":{"message":"Your account has reached its usage limit.","resets_in_seconds":3600}}`, nil,
			time.Hour, ""},
		{"Retry-After header", 429, "", http.Header{"Retry-After": {"90"}}, 90 * time.Second, ""},
		{"X-Ratelimit-Reset-Requests on 429 try again shortly", 429, "Too many requests, please try again shortly.",
			http.Header{"X-Ratelimit-Reset-Requests": {"7s"}}, 7 * time.Second, ""},
		{"reset duration in message", 429, "Weekly usage limit reached. Resets in 6hr 29min.", nil, 6*time.Hour + 29*time.Minute, ""},
		{"403 throttle reset duration", 403, "HTTP 403 (reset after 2m)", nil, 2 * time.Minute, ""},
		{"account-wide unified plan window", 429, "", plan("rejected", "five_hour"), 3 * time.Hour, "five_hour"},
		{"model-family unified plan window", 429, "", plan("rejected", "seven_day_family"), time.Minute, "seven_day_family"},
		{"allowed unified plan window", 429, "", plan("allowed", "five_hour"), time.Minute, ""},
	}
	for _, c := range cases {
		failure := answered(c.status, c.body, c.header)
		if !near(failure.RetryAfter, c.wait) || failure.Window != c.window {
			t.Errorf("%s: RetryAfter=%s Window=%q, want %s %q", c.name, failure.RetryAfter, failure.Window, c.wait, c.window)
		}
	}
	if past := answered(429, `{"error":{"message":"Rate limit.","resets_at":"2001-01-01T00:00:00Z"}}`, nil); past.RetryAfter != 0 {
		t.Errorf("past reset produced RetryAfter=%s", past.RetryAfter)
	}
	if shed := answered(503, `{"error":{"message":"model acme/fast-1 is saturated: request shed: request timed out in queue"}}`,
		http.Header{"X-Ratelimit-Remaining-Requests": {"499"}, "X-Ratelimit-Reset-Requests": {"4h59m"}}); shed.RetryAfter != 0 ||
		shed.Transport != "" {
		t.Errorf("503 queue shed got RetryAfter=%s Transport=%q, want 0 and empty", shed.RetryAfter, shed.Transport)
	}
	if unexhausted := answered(429, "Rate limit exceeded.",
		http.Header{"X-Ratelimit-Remaining": {"12"}, "X-Ratelimit-Reset": {"3600"}}); unexhausted.RetryAfter != 0 {
		t.Errorf("unexhausted x-ratelimit-reset produced RetryAfter=%s", unexhausted.RetryAfter)
	}
}

// Disconnected and Unexplained size-heuristic flags are set only for statusless disconnects and unmatched 400s.
func TestTheSizeGuessesAreStampedAtTheTwoSizePointsAlone(t *testing.T) {
	t.Parallel()
	drops := []struct {
		name         string
		err          error
		disconnected bool
	}{
		{"EOF before response", &url.Error{Op: "Post", URL: "https://api.acme.test/v1", Err: io.EOF}, true},
		{"peer closed mid-body", errors.New("peer closed connection without sending complete message body"), true},
		{"server disconnected", errors.New("Server disconnected without sending a response"), true},
		{"connection reset by peer", errors.New("connection reset by peer"), true},
		{"unexpected EOF", io.ErrUnexpectedEOF, true},
		{"connection refused", errors.New("connect ECONNREFUSED 10.0.0.5:443"), false},
		{"response ended prematurely", errors.New("response ended prematurely"), false},
		{"TLS alert", errors.New("[SSL: BAD_RECORD_MAC] sslv3 alert bad record mac"), false},
		{"context deadline exceeded", &url.Error{Op: "Post", URL: "https://api.acme.test/v1", Err: context.DeadlineExceeded}, false},
		{"TCP dial refused", &url.Error{Op: "Post", URL: "https://api.acme.test/v1", Err: &net.OpError{Op: "dial", Net: "tcp",
			Err: errors.New("connect: connection refused")}}, false},
		{"unrecognized error", errors.New("something exploded"), false},
	}
	for _, c := range drops {
		failure := dropped(t, c.err)
		if failure.Disconnected != c.disconnected || failure.Unexplained {
			t.Errorf("%s: disconnected=%v unexplained=%v (%s)", c.name, failure.Disconnected, failure.Unexplained, failure.Reason)
		}
	}
	if failure := answered(502, "server disconnected", nil); failure.Disconnected {
		t.Error("HTTP 502 disconnect should not set Disconnected")
	}
	if failure := streamed(map[string]any{"error": map[string]any{"message": "peer closed connection"}}); !failure.Disconnected {
		t.Error("statusless stream disconnect should set Disconnected")
	}
	bad := []struct {
		name        string
		body        string
		unexplained bool
	}{
		{"bare 400", "", true},
		{"single-word 400", `{"error":{"message":"Error"}}`, true},
		{"unmatched descriptive 400", `{"detail":"Field 'messages[3].name' must match the pattern of a tool name."}`, true},
		{"400 overflow", "This model's maximum context length is 8192 tokens.", false},
		{"400 unsupported parameter", `{"error":{"message":"Unsupported parameter: 'logprobs'.","code":"unsupported_parameter"}}`, false},
		{"400 empty message", "messages: text content blocks must be non-empty", false},
		{"400 reasoning field", `{"error":{"param":"reasoning.effort","error_code":"invalid_reasoning_effort"}}`, false},
		{"400 rate limit", "rate limit exceeded on this model", false},
		{"400 missing model", "The model acme/gone-1 does not exist.", false},
		{"400 route rejection", `{"error":{"message":"The model is not supported with this API key."}}`, true},
	}
	for _, c := range bad {
		failure := answered(400, c.body, nil)
		if failure.Unexplained != c.unexplained || failure.Disconnected {
			t.Errorf("%s: unexplained=%v disconnected=%v (%s)", c.name, failure.Unexplained, failure.Disconnected, failure.Reason)
		}
	}
	for _, status := range []int{401, 404, 422, 500} {
		if failure := answered(status, "", nil); failure.Unexplained || failure.Disconnected {
			t.Errorf("bare HTTP %d should not set size heuristic flags", status)
		}
	}
	if route := answered(400, `{"error":{"message":"The model is not supported with this API key."}}`, nil); !route.RouteRejects {
		t.Error("HTTP 400 route rejection should set RouteRejects")
	}
}

// Custom Classify hooks that modify the verdict clear gated heuristic flags and disable retry on non-backoff fallback.
func TestAReadingThatChangedTheVerdictDropsTheGatedFacts(t *testing.T) {
	t.Parallel()
	disconnect := errors.New("Server disconnected without sending a response")
	bare := []byte("Bad Request")
	week := []byte("Weekly usage limit reached.")
	route := []byte(`{"error":{"message":"The model is not supported with this API key."}}`)
	read := func(classify func(*provider.APIError)) Refused {
		return Refused{Route: acmeRoute, Model: "acme/fast-1", Classify: classify}
	}
	kept := read(func(*provider.APIError) {})
	if f, _ := kept.Transport(context.Background(), disconnect).(*provider.APIError); !f.Disconnected {
		t.Error("no-op hook dropped Disconnected")
	}
	if f := kept.HTTP(400, bare, nil); !f.Unexplained {
		t.Error("no-op hook dropped Unexplained")
	}
	if f := kept.HTTP(429, week, nil); !f.QuotaWindow {
		t.Error("no-op hook dropped QuotaWindow")
	}
	changes := map[string]func(*provider.APIError){
		"reason":   func(f *provider.APIError) { f.Reason = provider.ReasonServerError },
		"hints":    func(f *provider.APIError) { f.Hints = provider.Hints{Rotate: true} },
		"retry":    func(f *provider.APIError) { f.Retry = new(true) },
		"compress": func(f *provider.APIError) { f.Compress = new(false) },
		"rotate":   func(f *provider.APIError) { f.Rotate = new(false) },
		"fallback": func(f *provider.APIError) { f.Fallback = new(true) },
	}
	for name, change := range changes {
		for _, refused := range []Refused{read(change), {Route: acmeRoute, Model: "acme/fast-1", Spec: provider.Spec{Classify: change}}} {
			if f, _ := refused.Transport(context.Background(), disconnect).(*provider.APIError); f.Disconnected {
				t.Errorf("hook changing %s kept Disconnected", name)
			}
			if f := refused.HTTP(400, bare, nil); f.Unexplained {
				t.Errorf("hook changing %s kept Unexplained", name)
			}
			if f := refused.HTTP(429, week, nil); f.QuotaWindow {
				t.Errorf("hook changing %s kept QuotaWindow", name)
			}
			if f := refused.HTTP(400, route, nil); f.RouteRejects {
				t.Errorf("hook changing %s kept RouteRejects", name)
			}
		}
	}
	overflow := read(func(f *provider.APIError) { f.Reason = provider.ReasonContextOverflow }).HTTP(400, bare, nil)
	if overflow.Kind != provider.ErrContextOverflow {
		t.Errorf("hook reason override produced Kind=%s", overflow.Kind)
	}
	fallsBack := func(f *provider.APIError) { f.Fallback = new(true) }
	if f := read(fallsBack).HTTP(500, []byte("Internal Server Error"), nil); f.Retryable() {
		t.Error("hook setting Fallback on 500 should clear Retry")
	}
	if f := read(fallsBack).HTTP(429, []byte("Rate limit exceeded."), nil); f.Retry != nil || !f.Retryable() {
		t.Error("hook setting Fallback on 429 should preserve backoff retry")
	}
	if f := read(func(f *provider.APIError) { f.Fallback, f.Retry = new(true), new(true) }).HTTP(500, []byte("oops"), nil); !f.Retryable() {
		t.Error("hook explicit Retry=true should not be overridden")
	}
}

func TestTransientRecognizesHighDemandUsageLimit(t *testing.T) {
	t.Parallel()
	c := &classing{message: "your account has reached its usage limit during high demand"}
	if !c.transient() {
		t.Error("transient() = false for high-demand usage limit, want true")
	}
}

// Upstream names a router reply's backend from its provider field, else from the letters before the first separator of its ID.
func TestTheUpstreamIsReadFromARouterReply(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		reply map[string]any
		want  string
	}{
		{map[string]any{"provider": "acme", "id": "gen-1"}, "acme"},
		{map[string]any{"id": "gen-123"}, "gen"},
		{map[string]any{"id": "chatcmpl_9"}, "chatcmpl"},
		{map[string]any{"id": "123-x"}, ""},
		{map[string]any{}, ""},
	} {
		if got := Upstream(c.reply); got != c.want {
			t.Errorf("Upstream(%v) = %q, want %q", c.reply, got, c.want)
		}
	}
}
