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

// TestHTTPStatusErrorShowsSafeText checks the refusal text: the address loses the credential in its query, the body shows on one line
// without the credential and the TAG characters and cut to rejectionChars characters, and Body keeps what the server sent.
func TestHTTPStatusErrorShowsSafeText(t *testing.T) {
	body := "<p>" + hostile + "</p>\n" + strings.Repeat("more ", 100)
	failure := &HTTPStatusError{Status: http.StatusBadGateway, Method: http.MethodPost, URL: home + "/mcp?api_key=secretvalue", Body: body}
	got := failure.Error()
	keepsSafe(t, "the refusal", got)
	shown, opened := strings.CutPrefix(got, "Server returned an error response (The server answered with HTTP status 502 to POST "+home+"/mcp?[REDACTED]: ")
	shown, closed := strings.CutSuffix(shown, ")")
	if !opened || !closed || !strings.HasPrefix(shown, "<p>refused [REDACTED] more more") || strings.Contains(shown, "\n") ||
		utf8.RuneCountInString(shown) != rejectionChars {
		t.Errorf("the refusal reads %q", got)
	}
	if failure.Body != body {
		t.Errorf("Error changed the body from the server to %q", failure.Body)
	}
	bare := &HTTPStatusError{Status: http.StatusNotFound, Method: http.MethodGet, URL: home + "/sse"}
	if got, want := bare.Error(), "Server returned an error response (The server answered with HTTP status 404 to GET "+home+"/sse)"; got != want {
		t.Errorf("a refusal without a body reads %q, want %q", got, want)
	}
}

// TestBodyHeadCutsAfterRedacting checks that BodyHead masks a secret before the cut: a private key longer than the head is masked whole,
// where a cut first would leave the key without its end line and show the key material.
func TestBodyHeadCutsAfterRedacting(t *testing.T) {
	material := strings.Repeat("MIIEvQIBADANBgkqhkiG9w0BAQEFAASC", 12)
	body := "refused:\n-----BEGIN PRIVATE KEY-----\n" + material + "\n-----END PRIVATE KEY-----\n" + hostile
	if got, want := BodyHead(body), "refused: [REDACTED PRIVATE KEY] refused [REDACTED]"; got != want {
		t.Errorf("BodyHead gives %q, want %q", got, want)
	}
	if got := BodyHead("  plain\n\ttext  "); got != "plain text" {
		t.Errorf("a plain body gives %q", got)
	}
}

// TestRejectionKeepsSafeText checks the rejection that a transport records from a real 400 answer: the address and the body are safe
// to show before anything reads them, and the refusal and Describe show them that way.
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
		t.Fatalf("the 400 answer ends with %v", err)
	}
	rejection := transport.Rejection()
	for what, text := range map[string]string{"the refusal": err.Error(), "the address": rejection.URL, "the body": rejection.Body,
		"the description": rejection.Describe()} {
		keepsSafe(t, what, text)
	}
	if rejection.URL != server.URL+"/mcp?[REDACTED]" {
		t.Errorf("the rejection keeps the address %q", rejection.URL)
	}
	if !strings.HasPrefix(rejection.Body, `{"error":"refused [REDACTED]"} x x`) || utf8.RuneCountInString(rejection.Body) != rejectionChars {
		t.Errorf("the rejection keeps the body %q", rejection.Body)
	}
	if want := "HTTP status 400 to POST " + rejection.URL + ": " + rejection.Body; rejection.Describe() != want {
		t.Errorf("Describe gives %q, want %q", rejection.Describe(), want)
	}
}

// TestStreamableShowsTheTypeSafely checks that an answer in a type other than MCP is refused with the type that the server sent, without
// its credential and TAG characters.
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
	want := "The server answered with a page of type text/x-[REDACTED], which is not MCP."
	if err := transport.Send(context.Background(), msg); err == nil || err.Error() != want {
		t.Errorf("an answer in another type ends with %v, want %q", err, want)
	}
}
