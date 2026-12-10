package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestSameOriginShowsTheHostSafely verifies that cross-origin SSE endpoints are rejected with a redacted host while same-origin relative endpoints resolve against the stream URL.
func TestSameOriginShowsTheHostSafely(t *testing.T) {
	_, err := sameOrigin(home+"/sse", "https://token=secretvalue"+smuggled+".evil.example.test/messages?session=a")
	want := "server directed messages to [REDACTED] instead of connected host mcp.example.test"
	if err == nil || err.Error() != want {
		t.Errorf("cross-origin endpoint error = %v, want %q", err, want)
	}
	if resolved, err := sameOrigin(home+"/sse", " /messages?session=a "); err != nil || resolved != home+"/messages?session=a" {
		t.Errorf("same-origin endpoint resolved to %q, err = %v", resolved, err)
	}
}

// TestStartSSEShowsTheTypeSafely verifies that non-SSE Content-Type errors redact credentials and strip TAG characters.
func TestStartSSEShowsTheTypeSafely(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/x-token=secretvalue"+smuggled+"; charset=utf-8")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	_, err := StartSSE(context.Background(), HTTPOptions{URL: server.URL + "/sse"}, time.Minute)
	want := "SSE endpoint returned Content-Type text/x-[REDACTED] instead of text/event-stream"
	if err == nil || err.Error() != want {
		t.Errorf("non-SSE Content-Type error = %v, want %q", err, want)
	}
}
