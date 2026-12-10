package mcp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestHTTPStatusErrorShowsSafeText verifies that HTTPStatusError redacts URL credentials, strips TAG characters, and truncates the single-line body excerpt while leaving Body unmodified.
func TestHTTPStatusErrorShowsSafeText(t *testing.T) {
	body := "<p>" + hostile + "</p>\n" + strings.Repeat("more ", 100)
	failure := &HTTPStatusError{Status: http.StatusBadGateway, Method: http.MethodPost, URL: home + "/mcp?api_key=secretvalue", Body: body}
	got := failure.Error()
	keepsSafe(t, "error message", got)
	shown, opened := strings.CutPrefix(got, "Server returned an error response (HTTP status 502 from POST "+home+"/mcp?[REDACTED]: ")
	shown, closed := strings.CutSuffix(shown, ")")
	if !opened || !closed || !strings.HasPrefix(shown, "<p>refused [REDACTED] more more") || strings.Contains(shown, "\n") ||
		utf8.RuneCountInString(shown) != rejectionChars {
		t.Errorf("unexpected error message: %q", got)
	}
	if failure.Body != body {
		t.Errorf("Error() mutated Body to %q", failure.Body)
	}
	bare := &HTTPStatusError{Status: http.StatusNotFound, Method: http.MethodGet, URL: home + "/sse"}
	if got, want := bare.Error(), "Server returned an error response (HTTP status 404 from GET "+home+"/sse)"; got != want {
		t.Errorf("empty-body error = %q, want %q", got, want)
	}
}

// TestBodyHeadCutsAfterRedacting verifies that BodyHead redacts secrets before truncating so multi-line secrets spanning the boundary are masked completely.
func TestBodyHeadCutsAfterRedacting(t *testing.T) {
	material := strings.Repeat("MIIEvQIBADANBgkqhkiG9w0BAQEFAASC", 12)
	body := "refused:\n-----BEGIN PRIVATE KEY-----\n" + material + "\n-----END PRIVATE KEY-----\n" + hostile
	if got, want := BodyHead(body), "refused: [REDACTED PRIVATE KEY] refused [REDACTED]"; got != want {
		t.Errorf("BodyHead() = %q, want %q", got, want)
	}
	if got := BodyHead("  plain\n\ttext  "); got != "plain text" {
		t.Errorf("BodyHead(plain) = %q", got)
	}
}

// TestRejectionKeepsSafeText verifies that transport.Rejection() redacts URLs and single-line bodies before storing them.
func TestRejectionKeepsSafeText(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":"`+hostile+`"}`+"\n"+strings.Repeat("x ", 400))
	}))
	defer server.Close()
	transport, err := StartStreamableHTTP(HTTPOptions{URL: server.URL + "/mcp?token=secretvalue"})
	if err != nil {
		t.Fatal(err)
	}
	defer transport.Close()
	msg, err := NewRequest(MethodToolsCall, map[string]any{"name": "build"})
	if err != nil {
		t.Fatal(err)
	}
	err = transport.Send(context.Background(), msg)
	if status, ok := errors.AsType[*HTTPStatusError](err); !ok || status.Status != http.StatusBadRequest {
		t.Fatalf("HTTP 400 response error = %v", err)
	}
	rejection := transport.Rejection()
	for what, text := range map[string]string{"error": err.Error(), "URL": rejection.URL, "body": rejection.Body,
		"description": rejection.Describe()} {
		keepsSafe(t, what, text)
	}
	if rejection.URL != server.URL+"/mcp?[REDACTED]" {
		t.Errorf("rejection.URL = %q", rejection.URL)
	}
	if !strings.HasPrefix(rejection.Body, `{"error":"refused [REDACTED]"} x x`) || utf8.RuneCountInString(rejection.Body) != rejectionChars {
		t.Errorf("rejection.Body = %q", rejection.Body)
	}
	if want := "HTTP status 400 to POST " + rejection.URL + ": " + rejection.Body; rejection.Describe() != want {
		t.Errorf("Describe() = %q, want %q", rejection.Describe(), want)
	}
}

// TestStreamableShowsTheTypeSafely verifies that non-MCP Content-Type errors redact credentials and strip TAG characters.
func TestStreamableShowsTheTypeSafely(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/x-token=secretvalue"+smuggled)
		io.WriteString(w, "<html></html>")
	}))
	defer server.Close()
	transport, err := StartStreamableHTTP(HTTPOptions{URL: server.URL + "/mcp"})
	if err != nil {
		t.Fatal(err)
	}
	defer transport.Close()
	msg, err := NewRequest(MethodToolsCall, map[string]any{"name": "build"})
	if err != nil {
		t.Fatal(err)
	}
	want := "server returned unsupported Content-Type text/x-[REDACTED] (expected MCP response)"
	if err := transport.Send(context.Background(), msg); err == nil || err.Error() != want {
		t.Errorf("non-MCP Content-Type error = %v, want %q", err, want)
	}
}
