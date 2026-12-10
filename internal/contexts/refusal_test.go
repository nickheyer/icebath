package contexts_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

// The classifier of a route of the test's own, whose failures the context host weighs
var acme = transport.Refused{Route: provider.Route{Provider: "acme", Model: "acme/fast-1", BaseURL: "https://api.acme.test/v1"},
	Model: "acme/fast-1"}

func answered(status int, body string) error {
	return acme.HTTP(status, []byte(body), nil)
}

func dropped(err error) error {
	return acme.Transport(context.Background(), err)
}

// Sessions of each size the guesses weigh
var (
	small     = contexts.Load{Tokens: 5_000, Window: 200_000, Messages: 10}
	large     = contexts.Load{Tokens: 180_000, Window: 200_000, Messages: 300}
	wordy     = contexts.Load{Tokens: 109_962, Window: 272_000, Messages: 223}
	reasoning = contexts.Load{Tokens: 180_000, Window: 200_000, Messages: 300, Reasons: true}
)

// A refusal the classifier read as one of size is one, at any size of the session. A dropped connection and a 400 that names nothing are
// refusals of size only on a session large enough, as upstream weighs them, and never when the connection never opened, the model takes
// reasoning, the 400 says what is wrong, or a plugin or hook read the failure its own way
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
		{"an overflow on a small session", answered(400, "This model's maximum context length is 8192 tokens."), small, contexts.Overflow},
		{"a body too large on a small session", answered(413, ""), small, contexts.TooLarge},
		{"a byte cap on a small session", answered(400, "Request body size exceeds the maximum allowed limit"), small, contexts.TooLarge},
		{"a long request the tier covers only with extra usage", answered(429, "Extra usage is required for long context requests over 200k "+
			"tokens"), small, contexts.LongTier},
		{"a picture over the limit", answered(400, "image exceeds 5 MB maximum"), small, contexts.ImageTooLarge},
		{"a server that hung up on a large session", dropped(disconnect), large, contexts.Overflow},
		{"a server that hung up on a small session", dropped(disconnect), small, ""},
		{"a server that hung up on a session past six tenths of its window", dropped(disconnect),
			contexts.Load{Tokens: 150_000, Window: 200_000}, contexts.Overflow},
		{"a server that hung up on a session of many messages", dropped(disconnect),
			contexts.Load{Tokens: 1_000, Window: 200_000, Messages: 201}, contexts.Overflow},
		{"a server that hung up on a session small for its large window", dropped(disconnect),
			contexts.Load{Tokens: 150_000, Window: 1_000_000, Messages: 300}, ""},
		{"a peer that closed mid body on a large session", dropped(errors.New("peer closed connection without sending complete message")),
			large, contexts.Overflow},
		{"a reset by the peer on a large session", dropped(errors.New("Connection reset by peer")), large, contexts.Overflow},
		{"a server that hung up on a model that takes reasoning", dropped(disconnect), reasoning, ""},
		{"a connection refused on a large session", dropped(errors.New("connect ECONNREFUSED 10.0.0.5:443")), large, ""},
		{"a dial the peer reset on a large session", dropped(&url.Error{Op: "Post", URL: "https://api.acme.test/v1",
			Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection reset by peer")}}), large, ""},
		{"a name that did not resolve on a large session", dropped(&url.Error{Op: "Post", URL: "https://api.acme.test/v1",
			Err: &net.DNSError{Err: "server misbehaving: connection reset by peer", Name: "api.acme.test"}}), large, ""},
		{"a stream closed early on a large session", dropped(errors.New("response ended prematurely")), large, ""},
		{"a TLS alert on a large session", dropped(errors.New("[SSL: BAD_RECORD_MAC] sslv3 alert bad record mac")), large, ""},
		{"a timeout on a large session", dropped(&url.Error{Op: "Post", URL: "https://api.acme.test/v1", Err: context.DeadlineExceeded}),
			large, ""},
		{"a disconnect a status came with", answered(502, "server disconnected"), large, ""},
		{"a 400 that names nothing on a large session", answered(400, `{"error":{"message":"Error"}}`), wordy, contexts.Overflow},
		{"a bare 400 on a session past four tenths of its window", answered(400, ""), contexts.Load{Tokens: 90_000, Window: 200_000},
			contexts.Overflow},
		{"a bare 400 on a session of many messages", answered(400, ""), contexts.Load{Tokens: 1_000, Window: 200_000, Messages: 81},
			contexts.Overflow},
		{"a bare 400 on a small session", answered(400, `{"error":{"message":"Error"}}`), small, ""},
		{"a bare 400 on a model that takes reasoning", answered(400, ""), reasoning, contexts.Overflow},
		{"a 400 that says what is wrong on a large session", answered(400, `{"detail":"Field 'messages[3].name' must match the pattern of `+
			`a tool name."}`), wordy, ""},
		{"a 400 nested detail that says what is wrong", answered(400, `{"detail":{"message":"The requested model acme-x is retired for `+
			`this route."}}`), wordy, ""},
		{"a 400 of a transcript with no user query on a large session", answered(400, "No user query found in messages"), large, ""},
		{"a 400 of an empty message on a large session", answered(400, `{"errorMessage":"The provided request body is invalid: all messages `+
			`must have non-empty content","errorCode":"INVALID_REQUEST_BODY"}`), large, ""},
		{"a 400 whose structure names the reasoning field on a large session", answered(400, `{"error":{"param":"reasoning.effort",`+
			`"error_code":"invalid_reasoning_effort"}}`), large, ""},
		{"a 400 of a refused parameter on a large session", answered(400, `{"error":{"message":"Unknown parameter: 'x'.",`+
			`"code":"unknown_parameter"}}`), large, ""},
		{"a short 400 of a route that does not serve the model", answered(400, `{"error":{"message":"model_not_supported"}}`), large, ""},
		{"a 400 of a parameter the server added on a large session", answered(400, `{"error":{"message":"prompt_cache_retention is not `+
			`supported on this model","param":"prompt_cache_retention","code":"invalid_parameter"}}`), large, ""},
		{"a 408 on a large session", answered(408, `{"error":{"message":"Timed out reading request body. Try again, or use a smaller `+
			`request size.","code":"user_request_timeout"}}`), large, ""},
		{"a 401 on a large session", answered(401, ""), large, ""},
		{"a rate limit on a large session", answered(429, "Rate limit exceeded."), large, ""},
		{"a throttle that names tokens", dropped(errors.New("Throttling error: Too many tokens, please wait before trying again.")), large, ""},
		{"a hook's own reading of a disconnect", hooked.Transport(context.Background(), disconnect), large, ""},
		{"a hook's own reading of a bare 400", hooked.HTTP(400, nil, nil), large, ""},
		{"a hook that asks a compression of a server error", compressed.HTTP(500, []byte("Internal Server Error"), nil), small,
			contexts.Overflow},
		{"a hook that refuses the compression of an overflow", kept.HTTP(400, []byte("This model's maximum context length is 8192 tokens."),
			nil), large, ""},
		{"a failure no classifier read, of the overflow kind", &provider.APIError{StatusCode: 400, Kind: provider.ErrContextOverflow}, small,
			contexts.Overflow},
		{"a 413 no classifier read", &provider.APIError{StatusCode: 413, Kind: provider.ErrContextOverflow}, small, contexts.TooLarge},
		{"a bare 400 no classifier read on a large session", &provider.APIError{StatusCode: 400, Kind: provider.ErrInvalidRequest,
			Body: map[string]any{"error": map[string]any{"message": "Error"}}}, large, contexts.Overflow},
		{"a 400 no classifier read that says what is wrong", &provider.APIError{StatusCode: 400, Kind: provider.ErrInvalidRequest,
			Body: map[string]any{"message": "The tool named search was declared twice in the request."}}, large, ""},
		{"a 400 refused key no classifier read", &provider.APIError{StatusCode: 400, Kind: provider.ErrAuth}, large, ""},
		{"an error that is no refusal", errors.New("disk full"), large, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if got := contexts.Refused(c.err, c.load); got != c.want {
				t.Errorf("read as %q, want %q (%v)", got, c.want, c.err)
			}
		})
	}
}
