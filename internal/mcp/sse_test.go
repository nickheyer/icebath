package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestSameOriginShowsTheHostSafely checks how sameOrigin refuses an endpoint on another origin: the host that the server sent shows
// without its credential and TAG characters, and an endpoint on the same origin resolves against the stream address.
func TestSameOriginShowsTheHostSafely(t *testing.T) {
	_, err := sameOrigin(home+"/sse", "https://token=secretvalue"+smuggled+".evil.example.test/messages?session=a")
	want := "The server said to send messages to [REDACTED], which is not mcp.example.test, the server icebath connected to."
	if err == nil || err.Error() != want {
		t.Errorf("an endpoint on another origin ends with %v, want %q", err, want)
	}
	if resolved, err := sameOrigin(home+"/sse", " /messages?session=a "); err != nil || resolved != home+"/messages?session=a" {
		t.Errorf("an endpoint on the same origin resolves to %q, %v", resolved, err)
	}
}

// TestStartSSEShowsTheTypeSafely checks that a stream address that answers with a type other than an event stream is refused with the
// type that the server sent, without its credential and TAG characters.
func TestStartSSEShowsTheTypeSafely(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/x-token=secretvalue"+smuggled+"; charset=utf-8")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	_, err := StartSSE(context.Background(), HTTPOptions{URL: server.URL + "/sse"}, time.Minute)
	want := "The SSE address answered with a page of type text/x-[REDACTED] instead of an event stream."
	if err == nil || err.Error() != want {
		t.Errorf("a stream address that answers with another type ends with %v, want %q", err, want)
	}
}
