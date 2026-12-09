package mcp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// TestRequestErrorShowsSafeText checks the text of a stateless call that got no answer: the address and the reason lose the credential
// and the TAG characters, and the failure under it stays in the chain.
func TestRequestErrorShowsSafeText(t *testing.T) {
	failure := &RequestError{Err: unreached}
	if got, want := failure.Error(), "The request failed: "+shownUnreached; got != want {
		t.Errorf("the failure reads %q, want %q", got, want)
	}
	if wrapped, ok := errors.AsType[*url.Error](failure); !ok || wrapped != unreached {
		t.Errorf("the failure lost the error under it: %v", failure)
	}
}

// TestCallStatelessShowsTheAddressSafely calls a loopback server that declares an answer past the cap at an address with a credential
// in its query: the call fails with a RequestError that keeps ErrBodyTooLarge and shows the address through Redact.
func TestCallStatelessShowsTheAddressSafely(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(MaxBodyBytes+1))
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	_, err := CallStateless(context.Background(), nil, server.URL+"/mcp?token=secretvalue", "search", map[string]any{"query": "q"})
	shown := server.URL + "/mcp?[REDACTED]"
	want := `The request failed: Post "` + shown + `": The server at ` + shown + " says its answer has " + strconv.Itoa(MaxBodyBytes+1) +
		" bytes, more than " + strs.Size(float64(MaxBodyBytes)) + ", and the answer is too large to read."
	if _, ok := errors.AsType[*RequestError](err); !ok || !errors.Is(err, ErrBodyTooLarge) || err.Error() != want {
		t.Errorf("the call ends with %v, want a RequestError reading %q", err, want)
	}
}
