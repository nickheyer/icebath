package mcp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// TestRequestErrorShowsSafeText verifies that RequestError redacts URL credentials and TAG characters while preserving the wrapped error.
func TestRequestErrorShowsSafeText(t *testing.T) {
	failure := &RequestError{Err: unreached}
	if got, want := failure.Error(), "request failed: "+shownUnreached; got != want {
		t.Errorf("failure.Error() = %q, want %q", got, want)
	}
	if wrapped, ok := errors.AsType[*url.Error](failure); !ok || wrapped != unreached {
		t.Errorf("failure did not unwrap to original *url.Error: %v", failure)
	}
}

// TestCallStatelessShowsTheAddressSafely verifies that oversized stateless responses fail with RequestError wrapping ErrBodyTooLarge and a redacted URL.
func TestCallStatelessShowsTheAddressSafely(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(MaxBodyBytes+1))
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	_, err := CallStateless(context.Background(), nil, server.URL+"/mcp?token=secretvalue", "search", map[string]any{"query": "q"})
	shown := server.URL + "/mcp?[REDACTED]"
	want := `request failed: Post "` + shown + `": server at ` + shown + " declared Content-Length of " + strconv.Itoa(MaxBodyBytes+1) +
		" bytes (limit " + strs.Size(float64(MaxBodyBytes)) + "): response exceeds size limit"
	if _, ok := errors.AsType[*RequestError](err); !ok || !errors.Is(err, ErrBodyTooLarge) || err.Error() != want {
		t.Errorf("CallStateless error = %v, want RequestError %q", err, want)
	}
}
