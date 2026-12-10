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

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// What cures a refusal, as the retry loop, the credential pool and the fallback chain read it
var (
	onlyRetry  = provider.Hints{Retry: true}
	shrink     = provider.Hints{Retry: true, Compress: true}
	moveOn     = provider.Hints{Rotate: true, Fallback: true}
	waitOrMove = provider.Hints{Retry: true, Rotate: true, Fallback: true}
	elsewhere  = provider.Hints{Fallback: true}
	noCure     = provider.Hints{}
)

// A route of the test's own that the classifier reads refusals for
var acmeRoute = provider.Route{Provider: "acme", Model: "acme/fast-1", BaseURL: "https://api.acme.test/v1"}

// answered classifies a refusal the provider answered with a status, a body and headers
func answered(status int, body string, header http.Header) *provider.APIError {
	return Refused{Route: acmeRoute, Model: "acme/fast-1"}.HTTP(status, []byte(body), header)
}

// dropped classifies a request that failed on the way, before or while the answer came
func dropped(t *testing.T, err error) *provider.APIError {
	t.Helper()
	failure, ok := Refused{Route: acmeRoute, Model: "acme/fast-1"}.Transport(context.Background(), err).(*provider.APIError)
	if !ok {
		t.Fatalf("%v was not classified", err)
	}
	return failure
}

// streamed classifies an error the provider put inside its stream, with no status on the reply
func streamed(body map[string]any) *provider.APIError {
	return Refused{Route: acmeRoute, Model: "acme/fast-1"}.Stream(&StreamError{Body: body})
}

// Every refusal a provider answers with a status is read into the reason and the cures upstream's classifier gives it, so a spent account
// is never retried, a throttle is waited out or rotated past, a request too large is compressed and a refused shape falls back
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
		{"a bare 401 is a refused key", 401, "", nil, provider.ReasonAuth, moveOn},
		{"a 401 in the words of a proxy that could not connect is retried, the key never judged", 401,
			`{"error":{"message":"Authentication Error, All connection attempts failed","type":"auth_error","code":"401"}}`, nil,
			provider.ReasonTimeout, onlyRetry},
		{"a 401 naming the upstream it could not connect to", 401, "Cannot connect to host api.acme.test:443", nil,
			provider.ReasonTimeout, onlyRetry},
		{"a bare 403 is a refused key another credential does not cure", 403, "", nil, provider.ReasonAuth, elsewhere},
		{"a 403 a gateway stamps upstream_unavailable on is an outage", 403,
			`{"error":{"message":"Upstream service temporarily unavailable. Please retry later.","type":"upstream_unavailable",` +
				`"code":"upstream_unavailable"}}`, nil, provider.ReasonOverloaded, onlyRetry},
		{"a 403 typed as a permission refusal under a billing code is no bill", 403,
			`{"error":{"message":"Combo \"acme-fast\" is not allowed for this API key","type":"permission_error","code":"insufficient_quota"}}`,
			nil, provider.ReasonPolicyBlocked, elsewhere},
		{"a 403 permission refusal whose message is a quota wall is a bill", 403,
			`{"error":{"message":"You exceeded your current quota, please check your plan and billing details","type":"permission_error",` +
				`"code":"insufficient_quota"}}`, nil, provider.ReasonBilling, moveOn},
		{"a 403 permission refusal whose code names the workspace's reasoning policy stops", 403,
			`{"error":{"message":"Request not permitted","type":"permission_denied","code":"reasoning_effort_not_allowed"}}`, nil,
			provider.ReasonReasoningConfig, noCure},
		{"a 403 permission refusal whose code names a region", 403,
			`{"error":{"message":"Request not permitted","type":"permission_denied","code":"unsupported_country_region_territory"}}`, nil,
			provider.ReasonRegionBlocked, elsewhere},
		{"a 403 spending wall", 403, `{"error":{"message":"Budget limit exceeded (monthly limit)","type":"permission_error"}}`, nil,
			provider.ReasonBilling, moveOn},
		{"a 403 of a region the provider does not serve", 403, "This service is not available in your region.", nil,
			provider.ReasonRegionBlocked, elsewhere},
		{"a 403 page of a firewall in front of the provider", 403, "<html><h1>Sorry, you have been blocked</h1></html>", nil,
			provider.ReasonUpstreamBlocked, elsewhere},
		{"a 403 throttle that names when it lifts", 403, "HTTP 403 (reset after 2m)", nil, provider.ReasonRateLimit, waitOrMove},
		{"a bare 402 is a spent account", 402, "", nil, provider.ReasonBilling, moveOn},
		{"a 402 in words no pattern knows is still a spent account", 402, "余额不足", nil, provider.ReasonBilling, moveOn},
		{"a 402 usage limit that names a reset is waited out", 402,
			`{"error":{"message":"Usage limit reached, try again in 5 minutes"}}`, nil, provider.ReasonRateLimit, waitOrMove},
		{"a 404 of a model the free tier leaves out is a bill", 404,
			`{"status":404,"message":"Model 'acme/big-1' is not available on the Free Tier. Upgrade or pick a free model."}`, nil,
			provider.ReasonBilling, moveOn},
		{"a 404 of a model that needs credits is a bill", 404,
			`{"status":404,"message":"Model 'acme/big-1' requires available credits. Your account balance is too low to use paid models."}`,
			nil, provider.ReasonBilling, moveOn},
		{"a 404 of a retired free route is a missing model", 404,
			`{"status":404,"message":"This model is no longer free. To continue using the paid variant, switch to 'acme/big-1'."}`, nil,
			provider.ReasonModelNotFound, elsewhere},
		{"a 404 naming a missing model", 404, "model not found", nil, provider.ReasonModelNotFound, elsewhere},
		{"a bare 404 is a wrong address retried so its words reach the user", 404, "", nil, provider.ReasonUnknown, onlyRetry},
		{"a 408 is a timeout retried and never compressed", 408,
			`{"error":{"message":"Timed out reading request body. Try again, or use a smaller request size.","code":"user_request_timeout"}}`,
			nil, provider.ReasonTimeout, onlyRetry},
		{"a 413 is a body too large to send, compressed", 413, "", nil, provider.ReasonPayloadTooLarge, shrink},
		{"a bare 429 is a throttle", 429, "", nil, provider.ReasonRateLimit, waitOrMove},
		{"a 429 usage limit with no reset is a spent account", 429,
			`{"error":{"type":"usage_limit_reached","message":"Your account has reached its usage limit."}}`, nil, provider.ReasonBilling, moveOn},
		{"a 429 usage limit whose body states a reset is a throttle", 429,
			`{"error":{"type":"usage_limit_reached","message":"Your account has reached its usage limit.","resets_in_seconds":3600}}`, nil,
			provider.ReasonRateLimit, waitOrMove},
		{"a 429 usage limit whose body states a reset instant is a throttle", 429,
			`{"error":{"type":"usage_limit_reached","message":"Your account has reached its usage limit.","resets_at":"2099-08-24T10:00:00Z"}}`,
			nil, provider.ReasonRateLimit, waitOrMove},
		{"a 429 usage limit whose headers ask a wait is a throttle", 429,
			`{"error":{"type":"usage_limit_reached","message":"Your account has reached its usage limit."}}`,
			http.Header{"Retry-After": {"3600"}}, provider.ReasonRateLimit, waitOrMove},
		{"a 429 usage limit whose headers state the limiter's reset is a throttle", 429,
			`{"error":{"type":"usage_limit_reached","message":"Your account has reached its usage limit."}}`,
			http.Header{"X-Ratelimit-Reset": {"3600"}}, provider.ReasonRateLimit, waitOrMove},
		{"a 429 quota wall", 429, "Monthly quota reached.", nil, provider.ReasonBilling, moveOn},
		{"a 429 key limit", 429, "API key limit exceeded.", nil, provider.ReasonBilling, moveOn},
		{"a 429 out of credits", 429, "Insufficient credits remaining.", nil, provider.ReasonBilling, moveOn},
		{"a 429 hard billing limit", 429, "hard billing limit reached for this key", nil, provider.ReasonBilling, moveOn},
		{"a 429 spend code", 429, `{"error":{"code":"organization_spend_limit_exceeded","message":"request rejected"}}`, nil,
			provider.ReasonBilling, moveOn},
		{"a 429 terminal quota code", 429, `{"error":{"code":"terminal_quota_exhausted","message":"request failed"}}`, nil,
			provider.ReasonBilling, moveOn},
		{"a 429 rate limit phrase is never a bill", 429, "Rate limit exceeded, please slow down.", nil, provider.ReasonRateLimit, waitOrMove},
		{"a 429 weekly limit that names its reset is a throttle", 429, "Weekly usage limit reached. Resets in 6hr 29min.", nil,
			provider.ReasonRateLimit, waitOrMove},
		{"a 429 weekly limit with no reset is a spent account", 429, "Weekly usage limit reached.", nil, provider.ReasonBilling, moveOn},
		{"a 429 usage limit available again later", 429, "usage limit reached, available in 42 minutes", nil, provider.ReasonRateLimit,
			waitOrMove},
		{"a 429 of an overloaded server keeps the key", 429, "The service may be temporarily overloaded, please try again later", nil,
			provider.ReasonOverloaded, onlyRetry},
		{"a 429 server overload keeps the key", 429,
			`{"error":{"message":"server overload, please try again later","type":"server_overload"}}`, nil, provider.ReasonOverloaded, onlyRetry},
		{"a 429 upstream outage keeps the key", 429,
			"Upstream model provider is temporarily unavailable. Please try again in a moment.", nil, provider.ReasonOverloaded, onlyRetry},
		{"a 429 an aggregator relays for its upstream keeps the key", 429,
			`{"error":{"message":"Provider returned error","code":429,"metadata":{"provider_name":"Upstream-A",` +
				`"raw":"{\"error\":{\"message\":\"Rate limit exceeded\"}}"}}}`, nil,
			provider.ReasonUpstreamRateLimit, provider.Hints{Retry: true, Fallback: true}},
		{"a 429 long request the tier covers only with extra usage", 429,
			"Extra usage is required for long context requests over 200k tokens", nil, provider.ReasonLongContextTier, shrink},
		{"a 500 is an internal error", 500, "Internal Server Error", nil, provider.ReasonServerError, onlyRetry},
		{"a 502 is an internal error", 502, "Bad Gateway", nil, provider.ReasonServerError, onlyRetry},
		{"a 500 that refuses a parameter is a refused shape, never a retry flood", 500,
			`{"error":{"message":"Unknown parameter: 'frequency_penalty'","code":"unknown_parameter"}}`, nil, provider.ReasonFormat, elsewhere},
		{"a 502 that refuses a parameter the request never carried is the server's own flake", 502,
			`{"error":{"message":"Unsupported parameter: prompt_cache_retention","code":"invalid_parameter"}}`, nil,
			provider.ReasonServerError, onlyRetry},
		{"a 500 of a memory ceiling backs off", 500, "predicted peak would exceed prefill safety cap 77.8GB. Reduce context length.", nil,
			provider.ReasonOverloaded, onlyRetry},
		{"a 500 that names an overflow is compressed", 500, "the prompt exceeds the context size of the slot (n_ctx_slot = 8192)", nil,
			provider.ReasonContextOverflow, shrink},
		{"a 503 is an overload", 503, "Service Unavailable", nil, provider.ReasonOverloaded, onlyRetry},
		{"a 529 is an overload", 529, "", nil, provider.ReasonOverloaded, onlyRetry},
		{"a 503 that names an overflow is compressed", 503, "This model's maximum context length is 8192 tokens.", nil,
			provider.ReasonContextOverflow, shrink},
		{"a 503 empty reply is never compressed", 503, "The provider returned an empty response despite retries.", nil,
			provider.ReasonServerError, onlyRetry},
		{"a 422 overflow of a validating server", 422, "Input validation error: `inputs` tokens + `max_new_tokens` must be <= 4096", nil,
			provider.ReasonContextOverflow, shrink},
		{"a 422 of another field is a refused shape", 422, `{"detail":[{"type":"missing","loc":["body","model"],"msg":"Field required"}]}`,
			nil, provider.ReasonFormat, elsewhere},
		{"another 4xx is a refused shape", 409, "Conflict", nil, provider.ReasonFormat, elsewhere},
		{"another 5xx is an internal error", 504, "Gateway Timeout", nil, provider.ReasonServerError, onlyRetry},
		{"a bare 400 falls back", 400, "Bad Request", nil, provider.ReasonFormat, elsewhere},
		{"a 400 that names the context window is compressed", 400,
			"This model's maximum context length is 200000 tokens. However, your messages resulted in 250000 tokens.", nil,
			provider.ReasonContextOverflow, shrink},
		{"a 400 overflow code whatever its words", 400, `{"error":{"message":"Request failed.","code":"context_length_exceeded"}}`, nil,
			provider.ReasonContextOverflow, shrink},
		{"a 400 of tokens past what one request may carry", 400,
			`{"error":{"code":"1210","message":"tokens in request more than max tokens allowed"}}`, nil, provider.ReasonContextOverflow, shrink},
		{"a 400 of a memory guard is no overflow", 400,
			"Prefill memory guard rejected request: Prefill would require ~13.87 GB peak, dynamic ceiling is 13.50 GB. Reduce context length.",
			nil, provider.ReasonOverloaded, onlyRetry},
		{"a 400 memory code whose words a proxy stripped", 400,
			`{"error":{"message":"Request failed.","code":"prefill_memory_exceeded"}}`, nil, provider.ReasonOverloaded, onlyRetry},
		{"a 400 of a refused parameter falls back", 400,
			`{"error":{"message":"Unsupported parameter: 'max_tokens' is not supported with this model.","param":"max_tokens",` +
				`"code":"unsupported_parameter"}}`, nil, provider.ReasonFormat, elsewhere},
		{"a 400 of an empty message is a refused shape, never an overflow", 400,
			`{"errorMessage":"The provided request body is invalid: acme messages.208: all messages must have non-empty content",` +
				`"errorCode":"INVALID_REQUEST_BODY","errorArgs":{"reason":"acme messages.208"}}`, nil, provider.ReasonFormat, elsewhere},
		{"a 400 of a transcript with no user query", 400, "No user query found in messages", nil, provider.ReasonFormat, elsewhere},
		{"a 400 template failure over no user query is no grammar", 400,
			"Unable to generate parser for this template. Automatic parser generation failed: raise_exception('No user query found in messages')",
			nil, provider.ReasonFormat, elsewhere},
		{"a 400 of a grammar the schema could not become", 400,
			"Unable to generate parser for this template. Automatic parser generation failed: error parsing grammar", nil,
			provider.ReasonGrammar, onlyRetry},
		{"a 400 of a lookaround pattern a schema validator refuses", 400,
			"Invalid JSON schema: regex lookaround is not supported. Found at $.properties.email.pattern.", nil, provider.ReasonGrammar, onlyRetry},
		{"a 400 of reasoning a route may not turn off", 400,
			"This request is not valid. Additional info: Reasoning is mandatory for this endpoint and cannot be disabled.", nil,
			provider.ReasonReasoningMandatory, onlyRetry},
		{"a 400 of a reasoning field by name", 400, "Unrecognized request argument supplied: reasoning_effort", nil,
			provider.ReasonReasoningMandatory, onlyRetry},
		{"a 400 of a reasoning level", 400,
			`{"error":{"message":"'reasoning_effort' must be one of: 'minimal', 'low', 'medium', 'high'","code":"invalid_parameter_error"}}`, nil,
			provider.ReasonReasoningMandatory, onlyRetry},
		{"a 400 whose structure alone names the reasoning field", 400,
			`{"error":{"param":"reasoning.effort","error_code":"invalid_reasoning_effort","retryable":false}}`, nil,
			provider.ReasonReasoningMandatory, onlyRetry},
		{"a 400 of a model id that holds a reasoning word is route gating", 400,
			"The model acme-k2-thinking is not supported when using this account", nil, provider.ReasonEntitlement, moveOn},
		{"a 400 of an encrypted replay, its code in any case", 400,
			`{"error":{"code":"Invalid_Encrypted_Content","message":"Bad request"}}`, nil, provider.ReasonEncrypted, onlyRetry},
		{"a 400 thinking signature code is an encrypted replay", 400,
			`{"error":{"code":"thinking_signature_invalid","message":"The reasoning signature is no longer valid."}}`, nil,
			provider.ReasonEncrypted, onlyRetry},
		{"a 400 of continuation identities", 400,
			`{"error":{"message":"Conflicting authenticated continuation identities.","type":"invalid_request_error","code":"invalid_value"}}`,
			nil, provider.ReasonEncrypted, onlyRetry},
		{"a 400 of a thinking block whose signature broke", 400,
			`{"error":{"type":"invalid_request_error","message":"messages.1.content.0: Invalid signature in thinking block"}}`, nil,
			provider.ReasonThinkingSignature, onlyRetry},
		{"a 400 of a parameter the server added itself is retried", 400,
			`{"error":{"message":"prompt_cache_retention is not supported on this model","type":"invalid_request_error",` +
				`"param":"prompt_cache_retention","code":"invalid_parameter"}}`, nil, provider.ReasonServerError, onlyRetry},
		{"a 400 of tool call arguments the model wrote neither retries nor falls back", 400,
			"invalid tool call arguments: expected a JSON object", nil, provider.ReasonFormat, noCure},
		{"a 400 of two messages of one role", 400, "Conversation roles must alternate user/assistant/user/assistant", nil,
			provider.ReasonRoleAlternation, elsewhere},
		{"a 400 of a key that is not valid", 400,
			`{"error":{"code":400,"message":"API key not valid. Please pass a valid API key.","status":"INVALID_ARGUMENT"}}`, nil,
			provider.ReasonAuth, moveOn},
		{"a 400 bad request whose details name an invalid key", 400,
			`{"error":{"code":400,"message":"Bad Request","status":"INVALID_ARGUMENT","details":[{"reason":"API_KEY_INVALID"}]}}`, nil,
			provider.ReasonAuth, moveOn},
		{"a 400 an aggregator relays for its upstream's key keeps the aggregator's key", 400,
			`{"error":{"message":"Provider returned error","code":400,"metadata":{"provider_name":"Upstream-A",` +
				`"raw":"{\"error\":{\"message\":\"Incorrect API key provided\"}}"}}}`, nil, provider.ReasonFormat, elsewhere},
		{"a 400 rate limit", 400, `{"error":{"message":"rate limit exceeded on this model"}}`, nil, provider.ReasonRateLimit, waitOrMove},
		{"a 400 throttle in its own words", 400,
			"Upstream error from Acme: Request rate increased too quickly. Please adjust your client logic.", nil,
			provider.ReasonRateLimit, waitOrMove},
		{"a 400 out of credit", 400, `{"error":{"type":"invalid_request_error","message":"Your credit balance is too low to access the API."}}`,
			nil, provider.ReasonBilling, moveOn},
		{"a 400 of a content filter", 400, `{"error":{"message":"Content Exists Risk","type":"AI_APICallError"}}`, nil,
			provider.ReasonContentPolicy, elsewhere},
		{"a 400 of a tool result's parts", 400,
			"Error code: 400 - {'error': {'code': '400', 'message': 'Param Incorrect', 'param': 'text is not set', 'type': ''}}", nil,
			provider.ReasonToolMedia, onlyRetry},
		{"a 400 of a picture that would not decode", 400, "Invalid PNG image.", nil, provider.ReasonImageCorrupt, onlyRetry},
		{"a 400 of a picture over the limit", 400, "image exceeds 5 MB maximum: 7340032 bytes > 5242880 bytes", nil,
			provider.ReasonImageTooLarge, onlyRetry},
		{"a 400 data policy code", 400, `{"error":{"code":"data_policy_denied","message":"No model serves this data use."}}`, nil,
			provider.ReasonDataPolicy, noCure},
		{"a 400 of a guardrail", 400, `{"error":{"message":"Request blocked: prompt injection patterns detected"}}`, nil,
			provider.ReasonGuardrail, elsewhere},
		{"a 400 of a body over a byte cap is compressed", 400,
			"Server received a request which exceeds maximum allowed content length. RequestSize(bytes): 34021227, Limit(bytes): 33554432.",
			nil, provider.ReasonPayloadTooLarge, shrink},
		{"a 400 request body size cap", 400, "Request body size exceeds the maximum allowed limit", nil, provider.ReasonPayloadTooLarge, shrink},
		{"a 400 content length cap", 400, "Content-Length exceeds the maximum allowed request size", nil, provider.ReasonPayloadTooLarge, shrink},
		{"a 400 body cap a code of a shape names", 400,
			`{"code":400,"reason":"INVALID_REQUEST_BODY","message":"request body too large, must be less than 20MB"}`, nil,
			provider.ReasonPayloadTooLarge, shrink},
		{"a 400 request size cap whose message sits in another field", 400,
			`{"code":1214,"msg":"Request size exceeds the limit of {0}","success":false}`, nil, provider.ReasonPayloadTooLarge, shrink},
		{"a 400 decoded body cap", 400,
			"Upstream request failed: [invalid_request_error] decoded body exceeds 50331648 bytes (request_id: 01KB7Z3)", nil,
			provider.ReasonPayloadTooLarge, shrink},
		{"a 400 of a field's length is no byte cap", 400,
			`{"error":{"message":"tools[0].description content length exceeds maximum allowed","type":"invalid_request_error","param":null,` +
				`"code":null}}`, nil, provider.ReasonFormat, elsewhere},
		{"a 400 of a response's size is no byte cap", 400, "response body size exceeds the maximum allowed", nil, provider.ReasonFormat,
			elsewhere},
		{"a 400 token cap in byte words is no byte cap", 400, "Request body too large for acme-4 model. Max size: 8000 tokens.", nil,
			provider.ReasonFormat, elsewhere},
		{"a 400 page size parameter is no byte cap", 400, "request size parameter page_size exceeds the maximum of 100", nil,
			provider.ReasonFormat, elsewhere},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			failure := answered(c.status, c.body, c.header)
			if failure.Reason != c.reason || failure.Hints != c.hints {
				t.Errorf("read as %s %+v, want %s %+v (%s)", failure.Reason, failure.Hints, c.reason, c.hints, failure.Message)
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

// A refused parameter the request carried is the request's own fault and falls back, where one the provider's own server added is retried
func TestAParameterTheRequestCarriedIsItsOwnFault(t *testing.T) {
	t.Parallel()
	body := []byte(`{"error":{"message":"prompt_cache_retention is not supported on this model","type":"invalid_request_error",` +
		`"param":"prompt_cache_retention","code":"invalid_parameter"}}`)
	added := Refused{Route: acmeRoute, Model: "acme/fast-1", Sent: map[string]any{"model": "acme/fast-1"}}.HTTP(400, body, nil)
	if added.Reason != provider.ReasonServerError || !added.Retryable() {
		t.Errorf("a parameter the request never carried read as %s, retry %v", added.Reason, added.Retryable())
	}
	carried := Refused{Route: acmeRoute, Model: "acme/fast-1", Sent: map[string]any{"prompt_cache_retention": "24h"}}.HTTP(400, body, nil)
	if carried.Reason != provider.ReasonFormat || carried.Retryable() || !carried.FallsBack() {
		t.Errorf("a parameter the request carried read as %s, retry %v, fallback %v", carried.Reason, carried.Retryable(), carried.FallsBack())
	}
}

// Failures on the way to the provider and errors inside a stream are read into the reason and the cure upstream's classifier gives them
func TestFailuresWithNoStatusAreReadIntoTheirReasonAndCure(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		err    error
		reason provider.Reason
		hints  provider.Hints
	}{
		{"a connection refused", errors.New("connect ECONNREFUSED 127.0.0.1:11434"), provider.ReasonTimeout, onlyRetry},
		{"a name that did not resolve", errors.New("[Errno -3] Temporary failure in name resolution"), provider.ReasonTimeout, onlyRetry},
		{"a fetch that failed", errors.New("TypeError: Failed to fetch"), provider.ReasonTimeout, onlyRetry},
		{"a proxy reset before headers", errors.New("upstream connect error or disconnect/reset before headers"), provider.ReasonTimeout,
			onlyRetry},
		{"a dial refused", &url.Error{Op: "Post", URL: "https://api.acme.test/v1", Err: &net.OpError{Op: "dial", Net: "tcp",
			Err: errors.New("connect: connection refused")}}, provider.ReasonTimeout, onlyRetry},
		{"a deadline", &url.Error{Op: "Post", URL: "https://api.acme.test/v1", Err: context.DeadlineExceeded}, provider.ReasonTimeout, onlyRetry},
		{"a server that hung up before it answered", &url.Error{Op: "Post", URL: "https://api.acme.test/v1", Err: io.EOF},
			provider.ReasonTimeout, onlyRetry},
		{"a peer that closed mid body", errors.New("peer closed connection without sending complete message body (incomplete chunked read)"),
			provider.ReasonTimeout, onlyRetry},
		{"a server that disconnected", errors.New("Server disconnected without sending a response"), provider.ReasonTimeout, onlyRetry},
		{"a reset by the peer", errors.New("Connection reset by peer"), provider.ReasonTimeout, onlyRetry},
		{"a stream closed early", errors.New("response ended prematurely"), provider.ReasonTimeout, onlyRetry},
		{"a passing TLS alert", errors.New("[SSL: BAD_RECORD_MAC] sslv3 alert bad record mac (_ssl.c:2580)"), provider.ReasonTimeout, onlyRetry},
		{"a certificate that does not verify fails fast", &url.Error{Op: "Post", URL: "https://api.acme.test/v1",
			Err: x509.UnknownAuthorityError{}}, provider.ReasonCertificate, elsewhere},
		{"a certificate failure in words", errors.New("[SSL: CERTIFICATE_VERIFY_FAILED] certificate verify failed: unable to get local " +
			"issuer certificate"), provider.ReasonCertificate, elsewhere},
		{"the breaker that stopped asking a silent provider falls back at once",
			errors.New("The provider sent nothing back 6 times in a row, so icebath stopped asking. Switch models or start a new session."),
			provider.ReasonTimeout, elsewhere},
		{"a throttle that names tokens is no overflow", errors.New("Throttling error: Too many tokens, please wait before trying again."),
			provider.ReasonRateLimit, waitOrMove},
		{"too many tokens alone is an overflow", errors.New("Too many tokens"), provider.ReasonContextOverflow, shrink},
		{"an input past the allowed length", errors.New("Input length 131393 exceeds the maximum allowed input length of 131040 tokens."),
			provider.ReasonContextOverflow, shrink},
		{"a request past the maximum size", errors.New(`{"error":{"type":"request_too_large","message":"Request exceeds the maximum size"}}`),
			provider.ReasonPayloadTooLarge, shrink},
		{"a byte cap with no status", errors.New("Server received a request which exceeds maximum allowed content length. " +
			"RequestSize(bytes): 34021227, Limit(bytes): 33554432."), provider.ReasonPayloadTooLarge, shrink},
		{"an overload with no status", errors.New("API error: Overloaded - the service is temporarily overloaded"), provider.ReasonOverloaded,
			onlyRetry},
		{"a resource exhausted with no status", errors.New("RESOURCE_EXHAUSTED: Worker local total request limit reached (32/32)"),
			provider.ReasonRateLimit, waitOrMove},
		{"a memory limit with no status is no bill", errors.New("process memory limit exceeded: predicted peak would require ~78.57 GB."),
			provider.ReasonOverloaded, onlyRetry},
		{"a sign-in token that does not hold an account", errors.New("Failed to extract accountId from token"), provider.ReasonAuth, moveOn},
		{"a content filter with no status", errors.New("This content was flagged for possible cybersecurity risk. If this seems wrong, " +
			"try rephrasing your request."), provider.ReasonContentPolicy, elsewhere},
		{"a template that would not render", errors.New("Error rendering prompt with jinja template: unexpected end"), provider.ReasonFormat,
			elsewhere},
		{"a cancelled request has no cure", context.Canceled, provider.ReasonCancelled, noCure},
		{"words nothing reads are retried", errors.New("something exploded"), provider.ReasonUnknown, onlyRetry},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			failure := dropped(t, c.err)
			if failure.Reason != c.reason || failure.Hints != c.hints || failure.StatusCode != 0 {
				t.Errorf("read as %d %s %+v, want %s %+v (%s)", failure.StatusCode, failure.Reason, failure.Hints, c.reason, c.hints,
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
		{"a spend code inside a stream", map[string]any{"error": map[string]any{"code": "credit_balance_exhausted",
			"message": "request rejected"}}, 0, provider.ReasonBilling, moveOn},
		{"a rate limit code alone rotates and asks no fallback", map[string]any{"error": map[string]any{"code": "rate_limit_exceeded"}}, 0,
			provider.ReasonRateLimit, provider.Hints{Retry: true, Rotate: true}},
		{"a validation failure a frame that was no JSON carried", map[string]any{"error": map[string]any{"code": CodeNotJSON,
			"message": "request validation failed: unsupported reasoning_effort"}}, 0, provider.ReasonFormat, elsewhere},
		{"a frame that was no JSON and says nothing more", map[string]any{"error": map[string]any{"code": CodeNotJSON,
			"message": "upstream sent opaque plain-text stream data"}}, 0, provider.ReasonUnknown, onlyRetry},
		{"a prompt the safety filter blocked", map[string]any{"error": map[string]any{"code": CodePromptBlocked, "message": "SAFETY"}}, 0,
			provider.ReasonContentPolicy, elsewhere},
		{"a status the body names", map[string]any{"error": map[string]any{"code": 503.0, "status": "UNAVAILABLE",
			"message": "Service unavailable."}}, 503, provider.ReasonOverloaded, onlyRetry},
		{"a ban the body names with a 403", map[string]any{"error": map[string]any{"code": 403.0,
			"message": "Your account has been banned by the upstream provider", "metadata": map[string]any{"provider_name": "acme"}}}, 403,
			provider.ReasonAuth, elsewhere},
		{"a code of another provider's API means nothing here", map[string]any{"error": map[string]any{"code": "UNAVAILABLE"}}, 0,
			provider.ReasonUnknown, onlyRetry},
	}
	for _, c := range streams {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			failure := streamed(c.body)
			if failure.Reason != c.reason || failure.Hints != c.hints || failure.StatusCode != c.status {
				t.Errorf("read as %d %s %+v, want %d %s %+v", failure.StatusCode, failure.Reason, failure.Hints, c.status, c.reason, c.hints)
			}
		})
	}
}

// A code only a kind's API gives is read by the reason the kind maps it to, in any case
func TestAKindsOwnCodesDecideItsRefusals(t *testing.T) {
	t.Parallel()
	refused := Refused{Route: acmeRoute, Model: "acme/fast-1", Spec: provider.Spec{Codes: map[string]provider.Reason{
		"UNAVAILABLE": provider.ReasonOverloaded, "api_error": provider.ReasonServerError}}}
	for code, want := range map[string]provider.Reason{"UNAVAILABLE": provider.ReasonOverloaded, "unavailable": provider.ReasonOverloaded,
		"API_ERROR": provider.ReasonServerError} {
		failure := refused.Stream(&StreamError{Body: map[string]any{"error": map[string]any{"code": code}}})
		if failure.Reason != want || failure.Hints != onlyRetry {
			t.Errorf("%s read as %s %+v", code, failure.Reason, failure.Hints)
		}
	}
}

// The facts beside the verdict that the credential pool and the user read: a billing verdict whose body a content filter also sends, a
// spent allowance, a spent quota window, the refusing plan window and the upstream an aggregator names
func TestTheFactsBesideTheVerdict(t *testing.T) {
	t.Parallel()
	extra := answered(400, `{"error":{"type":"invalid_request_error","message":"You're out of extra usage. Add more at `+
		`example.test/settings/usage and keep going."}}`, nil)
	if extra.Reason != provider.ReasonBilling || extra.Hints != moveOn || !extra.Unverified {
		t.Errorf("an extra usage body read as %s %+v, unverified %v", extra.Reason, extra.Hints, extra.Unverified)
	}
	if plain := answered(400, `{"error":{"message":"Your credit balance is too low to access the API."}}`, nil); plain.Unverified {
		t.Error("a billing body no content filter sends was marked unverified")
	}
	if bare := dropped(t, errors.New("You're out of extra usage. Add more at example.test/settings/usage and keep going.")); bare.Reason !=
		provider.ReasonBilling || !bare.Unverified {
		t.Errorf("an extra usage error with no status read as %s, unverified %v", bare.Reason, bare.Unverified)
	}
	cases := []struct {
		name          string
		failure       *provider.APIError
		spent, window bool
		reason        provider.Reason
		upstream      string
	}{
		{"a quota wall names a spent allowance", answered(429, "Monthly quota reached.", nil), true, false, provider.ReasonBilling, ""},
		{"a rate limit phrase names none", answered(429, "Rate limit exceeded, please slow down.", nil), false, false,
			provider.ReasonRateLimit, ""},
		{"an overload names none", answered(429, "The service may be temporarily overloaded, please try again later", nil), false, false,
			provider.ReasonOverloaded, ""},
		{"a weekly limit that resets is a spent window", answered(429, "Weekly usage limit reached. Resets in 6hr 29min.", nil), true, true,
			provider.ReasonRateLimit, ""},
		{"a daily limit with no reset is a spent window", answered(403, "You have hit your daily limit for this key.", nil), true, true,
			provider.ReasonBilling, ""},
		{"a quota exceeded with no status is a spent window",
			dropped(t, errors.New("Quota exceeded for metric generate_requests_per_model_per_day")), true, true, provider.ReasonBilling, ""},
		{"an aggregator's upstream limit benches nothing", answered(429, `{"error":{"message":"Provider returned error","code":429,`+
			`"metadata":{"provider_name":"Upstream-A","raw":"{\"error\":{\"message\":\"quota exceeded for today\"}}"}}}`, nil), false, false,
			provider.ReasonUpstreamRateLimit, "Upstream-A"},
	}
	for _, c := range cases {
		f := c.failure
		if f.Spent != c.spent || f.QuotaWindow != c.window || f.Reason != c.reason || f.Upstream != c.upstream {
			t.Errorf("%s: %s spent %v window %v upstream %q", c.name, f.Reason, f.Spent, f.QuotaWindow, f.Upstream)
		}
	}
	if f := answered(400, "Daily quota of the free tier: request blocked for format.", nil); f.QuotaWindow {
		t.Error("a 400 was read as a spent quota window")
	}
}

// A wait the refusal states is kept on it, so the retry loop and the pool wait it out: the body's reset, the headers' wait, a reset its
// words name, and the plan window that refused the account, which for an account-wide window replaces a shorter wait the headers ask
func TestTheWaitARefusalStates(t *testing.T) {
	t.Parallel()
	// A wait read off a moment shrinks by the time that passed since the moment was written, whole seconds, and never grows: so a wait is
	// never more than the one stated and never less than it less that time, however slow the machine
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
		{"a relative reset in the body", 429, `{"error":{"message":"Your account has reached its usage limit.","resets_in_seconds":3600}}`, nil,
			time.Hour, ""},
		{"the headers' wait", 429, "", http.Header{"Retry-After": {"90"}}, 90 * time.Second, ""},
		{"a reset the words name", 429, "Weekly usage limit reached. Resets in 6hr 29min.", nil, 6*time.Hour + 29*time.Minute, ""},
		{"a throttle on a 403 that names its reset", 403, "HTTP 403 (reset after 2m)", nil, 2 * time.Minute, ""},
		{"an account-wide plan window over a shorter wait", 429, "", plan("rejected", "five_hour"), 3 * time.Hour, "five_hour"},
		{"a window of one family keeps the shorter wait", 429, "", plan("rejected", "seven_day_family"), time.Minute, "seven_day_family"},
		{"a window that allowed the request names none", 429, "", plan("allowed", "five_hour"), time.Minute, ""},
	}
	for _, c := range cases {
		failure := answered(c.status, c.body, c.header)
		if !near(failure.RetryAfter, c.wait) || failure.Window != c.window {
			t.Errorf("%s: waits %s in window %q, want %s in %q", c.name, failure.RetryAfter, failure.Window, c.wait, c.window)
		}
	}
	if past := answered(429, `{"error":{"message":"Rate limit.","resets_at":"2001-01-01T00:00:00Z"}}`, nil); past.RetryAfter != 0 {
		t.Errorf("a reset already past waits %s", past.RetryAfter)
	}
}

// The two size guesses are stamped at upstream's two size points alone: a server that dropped the connection with no status, and a 400 no
// rule read. A failure of any other shape carries neither
func TestTheSizeGuessesAreStampedAtTheTwoSizePointsAlone(t *testing.T) {
	t.Parallel()
	drops := []struct {
		name         string
		err          error
		disconnected bool
	}{
		{"a server that hung up before it answered", &url.Error{Op: "Post", URL: "https://api.acme.test/v1", Err: io.EOF}, true},
		{"a peer that closed mid body", errors.New("peer closed connection without sending complete message body"), true},
		{"a server that disconnected", errors.New("Server disconnected without sending a response"), true},
		{"a reset by the peer", errors.New("connection reset by peer"), true},
		{"a body that ended before its length", io.ErrUnexpectedEOF, true},
		{"a connection refused", errors.New("connect ECONNREFUSED 10.0.0.5:443"), false},
		{"a stream closed early", errors.New("response ended prematurely"), false},
		{"a TLS alert", errors.New("[SSL: BAD_RECORD_MAC] sslv3 alert bad record mac"), false},
		{"a timeout", &url.Error{Op: "Post", URL: "https://api.acme.test/v1", Err: context.DeadlineExceeded}, false},
		{"a dial refused", &url.Error{Op: "Post", URL: "https://api.acme.test/v1", Err: &net.OpError{Op: "dial", Net: "tcp",
			Err: errors.New("connect: connection refused")}}, false},
		{"words nothing reads", errors.New("something exploded"), false},
	}
	for _, c := range drops {
		failure := dropped(t, c.err)
		if failure.Disconnected != c.disconnected || failure.Unexplained {
			t.Errorf("%s: disconnected %v unexplained %v (%s)", c.name, failure.Disconnected, failure.Unexplained, failure.Reason)
		}
	}
	if failure := answered(502, "server disconnected", nil); failure.Disconnected {
		t.Error("a disconnect a status came with was stamped as one with none")
	}
	if failure := streamed(map[string]any{"error": map[string]any{"message": "peer closed connection"}}); !failure.Disconnected {
		t.Error("a disconnect a stream reported with no status was not stamped")
	}
	bad := []struct {
		name        string
		body        string
		unexplained bool
	}{
		{"a bare 400", "", true},
		{"a 400 whose message is a single word", `{"error":{"message":"Error"}}`, true},
		{"a descriptive 400 no rule reads", `{"detail":"Field 'messages[3].name' must match the pattern of a tool name."}`, true},
		{"a 400 overflow", "This model's maximum context length is 8192 tokens.", false},
		{"a 400 of a refused parameter", `{"error":{"message":"Unsupported parameter: 'logprobs'.","code":"unsupported_parameter"}}`, false},
		{"a 400 of an empty message", "messages: text content blocks must be non-empty", false},
		{"a 400 of a reasoning field", `{"error":{"param":"reasoning.effort","error_code":"invalid_reasoning_effort"}}`, false},
		{"a 400 rate limit", "rate limit exceeded on this model", false},
		{"a 400 of a missing model", "The model acme/gone-1 does not exist.", false},
		{"a 400 of a route that does not serve the model", `{"error":{"message":"The model is not supported with this API key."}}`, true},
	}
	for _, c := range bad {
		failure := answered(400, c.body, nil)
		if failure.Unexplained != c.unexplained || failure.Disconnected {
			t.Errorf("%s: unexplained %v disconnected %v (%s)", c.name, failure.Unexplained, failure.Disconnected, failure.Reason)
		}
	}
	for _, status := range []int{401, 404, 422, 500} {
		if failure := answered(status, "", nil); failure.Unexplained || failure.Disconnected {
			t.Errorf("a bare %d carried a size guess", status)
		}
	}
	if route := answered(400, `{"error":{"message":"The model is not supported with this API key."}}`, nil); !route.RouteRejects {
		t.Error("a 400 that says the route does not serve the model was not marked")
	}
}

// A plugin or hook that changed the verdict owns it, so the facts the built-in verdict's reason gated go with it; one that read the
// failure and changed nothing keeps them. A reading that asks a fallback and says nothing of a retry gets none, unless its reason is one
// the retry loop waits out first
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
		t.Error("a hook that changed nothing dropped the disconnect")
	}
	if f := kept.HTTP(400, bare, nil); !f.Unexplained {
		t.Error("a hook that changed nothing dropped the bare 400")
	}
	if f := kept.HTTP(429, week, nil); !f.QuotaWindow {
		t.Error("a hook that changed nothing dropped the spent window")
	}
	changes := map[string]func(*provider.APIError){
		"a reason":         func(f *provider.APIError) { f.Reason = provider.ReasonServerError },
		"the hints":        func(f *provider.APIError) { f.Hints = provider.Hints{Rotate: true} },
		"a retry decision": func(f *provider.APIError) { f.Retry = new(true) },
		"no compression":   func(f *provider.APIError) { f.Compress = new(false) },
		"a rotation":       func(f *provider.APIError) { f.Rotate = new(false) },
		"a fallback":       func(f *provider.APIError) { f.Fallback = new(true) },
	}
	for name, change := range changes {
		for _, refused := range []Refused{read(change), {Route: acmeRoute, Model: "acme/fast-1", Spec: provider.Spec{Classify: change}}} {
			if f, _ := refused.Transport(context.Background(), disconnect).(*provider.APIError); f.Disconnected {
				t.Errorf("a reading that changed %s kept the disconnect", name)
			}
			if f := refused.HTTP(400, bare, nil); f.Unexplained {
				t.Errorf("a reading that changed %s kept the bare 400", name)
			}
			if f := refused.HTTP(429, week, nil); f.QuotaWindow {
				t.Errorf("a reading that changed %s kept the spent window", name)
			}
			if f := refused.HTTP(400, route, nil); f.RouteRejects {
				t.Errorf("a reading that changed %s kept the route's refusal", name)
			}
		}
	}
	overflow := read(func(f *provider.APIError) { f.Reason = provider.ReasonContextOverflow }).HTTP(400, bare, nil)
	if overflow.Kind != provider.ErrContextOverflow {
		t.Errorf("a reason a hook gave left the kind %s", overflow.Kind)
	}
	fallsBack := func(f *provider.APIError) { f.Fallback = new(true) }
	if f := read(fallsBack).HTTP(500, []byte("Internal Server Error"), nil); f.Retryable() {
		t.Error("a hook that asked a fallback of a server error left it retried")
	}
	if f := read(fallsBack).HTTP(429, []byte("Rate limit exceeded."), nil); f.Retry != nil || !f.Retryable() {
		t.Error("a hook that asked a fallback of a rate limit stopped its backoff")
	}
	if f := read(func(f *provider.APIError) { f.Fallback, f.Retry = new(true), new(true) }).HTTP(500, []byte("oops"), nil); !f.Retryable() {
		t.Error("a hook's own retry was overruled")
	}
}
