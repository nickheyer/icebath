package migrate

import (
	"strings"
	"testing"
)

// Verify Shown masks credentials no fixed prefix marks, which only the address and flag passes of the redactor can catch: a password
// in a URL's user part, a token in its query, and the value of a credential flag in a server's command line.
func TestShownMasksCredentialsWithoutAKnownShape(t *testing.T) {
	const password, token = "correct-horse-battery-staple", "plainvalue123"
	for name, thing := range map[string]Thing{
		"provider address": {Value: Provider{Name: "custom", Address: "https://user:" + password + "@gateway.example.test/v1?api_key=" + token}},
		"server URL":       {Value: Server{Name: "remote-mcp", URL: "https://admin:" + password + "@mcp.example.test/sse?token=" + token}},
		"server command":   {Value: Server{Name: "local-mcp", Command: "npx", Args: []string{"-y", "mcp-client", "--api-key=" + token}}},
	} {
		got := thing.Shown()
		for _, secret := range []string{password, token} {
			if strings.Contains(got, secret) {
				t.Errorf("Shown() of the %s leaked %q: %q", name, secret, got)
			}
		}
	}
}
