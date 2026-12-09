package peers

import (
	"bufio"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// dangerous reports whether text has an escape sequence or a control character other than a tab or a line break
func dangerous(text string) bool {
	return strings.ContainsFunc(text, func(r rune) bool { return r < 0x20 && r != '\t' && r != '\n' || r >= 0x7f && r <= 0x9f })
}

// answering starts a server that answers every request with the status, the headers and the body, and returns its address
func answering(t *testing.T, status int, headers map[string]string, body string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for key, value := range headers {
			w.Header().Set(key, value)
		}
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// failed returns the failure from an exchange with the server at the address. The exchange decodes the answer into a map.
func failed(t *testing.T, base string) *Failure {
	t.Helper()
	var out map[string]any
	err := Exchange(t.Context(), base, Call{Path: "/v1/runs/run_1", Name: "The peer spark", Env: func(string) string { return "" }}, &out)
	failure, ok := errors.AsType[*Failure](err)
	if !ok {
		t.Fatalf("the exchange gave %v, want a failure", err)
	}
	return failure
}

// TestRefusalsShowPeerTextSafely checks every text that a refusal takes from another icebath's answer, the way upstream peer.py uses
// sanitize_display_text: the message from a JSON body, its code, the text in a body that is not JSON, the whole body when a JSON answer
// has no message, and the address in a redirect.
func TestRefusalsShowPeerTextSafely(t *testing.T) {
	for _, c := range []struct {
		name, body, message, code string
		status                    int
		headers                   map[string]string
	}{
		{name: "JSON message", status: 500, body: `{"error": {"message": "nope\u001b[2J\u0007", "code": "busy\u001b[1m"}}`, message: "nope",
			code: "busy"},
		{name: "plain text", status: 502, body: "\x1b[2Jnot-json\x07\r\nat all", message: "not-json at all"},
		{name: "JSON with no message", status: 500, body: `{"ok": false}`, message: `{"ok": false}`},
		{name: "web page", status: 502, body: "<html><body>\x1b[2JBad gateway</body></html>", message: ""},
		{name: "redirect", status: 302, headers: map[string]string{"Location": "http://other.example/\u009b2Jpath"},
			message: "It sends requests on to http://other.example/path. Give that as its address."},
	} {
		failure := failed(t, answering(t, c.status, c.headers, c.body))
		if failure.Message != c.message || failure.Code != c.code || failure.Status != c.status {
			t.Errorf("%s: the failure has message %q, code %q and status %d", c.name, failure.Message, failure.Code, failure.Status)
		}
		if said := failure.Error(); dangerous(said) || !strings.HasPrefix(said, "The peer spark ") {
			t.Errorf("%s: the failure says %q", c.name, said)
		}
	}
}

// TestAnswersShowPeerTextSafely checks an answer in the wrong shape and a malformed status line, the cases of upstream
// test_request_non_json_error_sanitized and test_status_malformed_status_line_is_sanitized_not_a_traceback.
func TestAnswersShowPeerTextSafely(t *testing.T) {
	said := failed(t, answering(t, 200, nil, "\x1b[2Jnot-json\x07")).Error()
	if dangerous(said) || !strings.Contains(said, "not-json") {
		t.Errorf("an answer that is not JSON says %q", said)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		if _, err := http.ReadRequest(bufio.NewReader(conn)); err != nil {
			return
		}
		conn.Write([]byte("XTTP/1.1 \x1b]2;PWNED\x07\x1b[2J 200 OK\r\n\r\n"))
	}()
	failure := failed(t, "http://"+listener.Addr().String())
	if said := failure.Error(); failure.Status != 0 || dangerous(said) || strings.Contains(said, "PWNED\x07") {
		t.Errorf("a malformed status line says %q", said)
	}
}
