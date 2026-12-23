package contexts_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// acme stubs HTTP/transport error classification for refusal tests.
var acme = transport.Refused{Route: provider.Route{Provider: "acme", Model: "acme/fast-1", BaseURL: "https://api.acme.test/v1"},
	Model: "acme/fast-1"}

func answered(status int, body string) error {
	return acme.HTTP(status, []byte(body), nil)
}

func dropped(err error) error {
	return acme.Transport(context.Background(), err)
}

// Representative session sizes used by Refused heuristics.
var (
	small     = contexts.Load{Tokens: 5_000, Window: 200_000, Messages: 10}
	large     = contexts.Load{Tokens: 180_000, Window: 200_000, Messages: 300}
	wordy     = contexts.Load{Tokens: 109_962, Window: 272_000, Messages: 223}
	reasoning = contexts.Load{Tokens: 180_000, Window: 200_000, Messages: 300, Reasons: true}
)

// Explicit classifier reasons apply at any size, whereas disconnects and bare 400s only trigger overflow on large non-reasoning sessions.
func TestASizeRefusalIsReadFromTheVerdictAndTheSession(t *testing.T) {
	t.Parallel()
	disconnect := &url.Error{Op: "Post", URL: "https://api.acme.test/v1", Err: io.EOF}
	hooked := transport.Refused{Route: acme.Route, Model: acme.Model, Classify: func(f *provider.APIError) { f.Retry = new(true) }}
	compressed := transport.Refused{Route: acme.Route, Model: acme.Model, Classify: func(f *provider.APIError) { f.Compress = new(true) }}
	kept := transport.Refused{Route: acme.Route, Model: acme.Model, Classify: func(f *provider.APIError) { f.Compress = new(false) }}
	cases := []struct {
		name string
		err  error
		load contexts.Load
		want contexts.Refusal
	}{
		{"overflow on a small session", answered(400, "This model's maximum context length is 8192 tokens."), small, contexts.Overflow},
		{"payload too large on a small session", answered(413, ""), small, contexts.TooLarge},
		{"byte cap on a small session", answered(400, "Request body size exceeds the maximum allowed limit"), small, contexts.TooLarge},
		{"long-context request requiring extra usage", answered(429, "Extra usage is required for long context requests over 200k "+
			"tokens"), small, contexts.LongTier},
		{"oversized image", answered(400, "image exceeds 5 MB maximum"), small, contexts.ImageTooLarge},
		{"disconnect on a large session", dropped(disconnect), large, contexts.Overflow},
		{"disconnect on a small session", dropped(disconnect), small, ""},
		{"disconnect past 60 percent of window", dropped(disconnect),
			contexts.Load{Tokens: 150_000, Window: 200_000}, contexts.Overflow},
		{"disconnect on many messages", dropped(disconnect),
			contexts.Load{Tokens: 1_000, Window: 200_000, Messages: 201}, contexts.Overflow},
		{"disconnect on a session small for its large window", dropped(disconnect),
			contexts.Load{Tokens: 150_000, Window: 1_000_000, Messages: 300}, ""},
		{"peer closed mid-body on a large session", dropped(errors.New("peer closed connection without sending complete message")),
			large, contexts.Overflow},
		{"connection reset by peer on a large session", dropped(errors.New("Connection reset by peer")), large, contexts.Overflow},
		{"disconnect on a reasoning model", dropped(disconnect), reasoning, ""},
		{"connection refused on a large session", dropped(errors.New("connect ECONNREFUSED 10.0.0.5:443")), large, ""},
		{"dial reset by peer on a large session", dropped(&url.Error{Op: "Post", URL: "https://api.acme.test/v1",
			Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection reset by peer")}}), large, ""},
		{"DNS failure on a large session", dropped(&url.Error{Op: "Post", URL: "https://api.acme.test/v1",
			Err: &net.DNSError{Err: "server misbehaving: connection reset by peer", Name: "api.acme.test"}}), large, ""},
		{"stream closed early on a large session", dropped(errors.New("response ended prematurely")), large, ""},
		{"TLS alert on a large session", dropped(errors.New("[SSL: BAD_RECORD_MAC] sslv3 alert bad record mac")), large, ""},
		{"timeout on a large session", dropped(&url.Error{Op: "Post", URL: "https://api.acme.test/v1", Err: context.DeadlineExceeded}),
			large, ""},
		{"502 disconnect status", answered(502, "server disconnected"), large, ""},
		{"generic 400 on a large session", answered(400, `{"error":{"message":"Error"}}`), wordy, contexts.Overflow},
		{"bare 400 past 40 percent of window", answered(400, ""), contexts.Load{Tokens: 90_000, Window: 200_000},
			contexts.Overflow},
		{"bare 400 on many messages", answered(400, ""), contexts.Load{Tokens: 1_000, Window: 200_000, Messages: 81},
			contexts.Overflow},
		{"bare 400 on a small session", answered(400, `{"error":{"message":"Error"}}`), small, ""},
		{"bare 400 on a reasoning model", answered(400, ""), reasoning, contexts.Overflow},
		{"descriptive 400 detail on a large session", answered(400, `{"detail":"Field 'messages[3].name' must match the pattern of `+
			`a tool name."}`), wordy, ""},
		{"nested 400 detail message", answered(400, `{"detail":{"message":"The requested model acme-x is retired for `+
			`this route."}}`), wordy, ""},
		{"400 missing user query on a large session", answered(400, "No user query found in messages"), large, ""},
		{"400 empty message on a large session", answered(400, `{"errorMessage":"The provided request body is invalid: all messages `+
			`must have non-empty content","errorCode":"INVALID_REQUEST_BODY"}`), large, ""},
		{"400 invalid reasoning param on a large session", answered(400, `{"error":{"param":"reasoning.effort",`+
			`"error_code":"invalid_reasoning_effort"}}`), large, ""},
		{"400 unknown parameter on a large session", answered(400, `{"error":{"message":"Unknown parameter: 'x'.",`+
			`"code":"unknown_parameter"}}`), large, ""},
		{"short 400 model_not_supported on a large session", answered(400, `{"error":{"message":"model_not_supported"}}`), large, ""},
		{"400 unsupported parameter on a large session", answered(400, `{"error":{"message":"prompt_cache_retention is not `+
			`supported on this model","param":"prompt_cache_retention","code":"invalid_parameter"}}`), large, ""},
		{"408 timeout on a large session", answered(408, `{"error":{"message":"Timed out reading request body. Try again, or use a smaller `+
			`request size.","code":"user_request_timeout"}}`), large, ""},
		{"401 on a large session", answered(401, ""), large, ""},
		{"rate limit on a large session", answered(429, "Rate limit exceeded."), large, ""},
		{"token throttle error on a large session", dropped(errors.New("Throttling error: Too many tokens, please wait before trying again.")), large, ""},
		{"hook override on disconnect", hooked.Transport(context.Background(), disconnect), large, ""},
		{"hook override on bare 400", hooked.HTTP(400, nil, nil), large, ""},
		{"hook forcing compression on 500", compressed.HTTP(500, []byte("Internal Server Error"), nil), small,
			contexts.Overflow},
		{"hook blocking compression on overflow", kept.HTTP(400, []byte("This model's maximum context length is 8192 tokens."),
			nil), large, ""},
		{"unclassified overflow error", &provider.APIError{StatusCode: 400, Kind: provider.ErrContextOverflow}, small,
			contexts.Overflow},
		{"unclassified 413 overflow", &provider.APIError{StatusCode: 413, Kind: provider.ErrContextOverflow}, small, contexts.TooLarge},
		{"unclassified bare 400 on a large session", &provider.APIError{StatusCode: 400, Kind: provider.ErrInvalidRequest,
			Body: map[string]any{"error": map[string]any{"message": "Error"}}}, large, contexts.Overflow},
		{"unclassified descriptive 400", &provider.APIError{StatusCode: 400, Kind: provider.ErrInvalidRequest,
			Body: map[string]any{"message": "The tool named search was declared twice in the request."}}, large, ""},
		{"unclassified 400 auth error", &provider.APIError{StatusCode: 400, Kind: provider.ErrAuth}, large, ""},
		{"non-API error", errors.New("disk full"), large, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if got := contexts.Refused(c.err, c.load); got != c.want {
				t.Errorf("Refused = %q, want %q (%v)", got, c.want, c.err)
			}
		})
	}
}
