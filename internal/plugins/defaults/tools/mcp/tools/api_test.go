package tools

import "testing"

// TestRedirectedReportsWhetherTheClientReceives verifies that a client's redirect replaces the server's unless the server's OAuth client
// pins a redirect port, and says which happened, so a sign-in never waits for a callback the client will not receive.
func TestRedirectedReportsWhetherTheClientReceives(t *testing.T) {
	client := "http://127.0.0.1:9/callback"
	pinned := map[string]any{"url": "https://mcp.example.test/mcp", "oauth": map[string]any{"client_id": "client-a", "redirect_port": 8765}}
	if out, applied := redirected(pinned, client); applied || table(out["oauth"])["redirect_uri"] != nil {
		t.Errorf("redirected() with a pinned port = (%v, %v), want the server's redirect kept", out, applied)
	}
	open := map[string]any{"url": "https://mcp.example.test/mcp"}
	if out, applied := redirected(open, client); !applied || table(out["oauth"])["redirect_uri"] != client {
		t.Errorf("redirected() = (%v, %v), want the client's redirect", out, applied)
	}
}
