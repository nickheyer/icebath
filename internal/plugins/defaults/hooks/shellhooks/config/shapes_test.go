package config

import (
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

// TestAWebhookAddressThatHoldsItsSecretIsMasked verifies that the address of each service a webhook most often posts to whose secret
// rides in its path or host is masked wherever text is masked, the service it names kept readable, and so where a webhook's address is
// shown in the settings (/settings in a chat included); and that an address that holds no secret in such a form is left as written.
func TestAWebhookAddressThatHoldsItsSecretIsMasked(t *testing.T) {
	host := redact.New()
	host.Declaring(func() []redact.Shape {
		var out []redact.Shape
		for _, shape := range webhookShapes() {
			out = append(out, redact.Shape{Address: shape.Address})
		}
		return out
	})
	host.Refresh()
	t.Cleanup(redact.New().Refresh)
	for _, listed := range host.Listed() {
		if listed.Declared && listed.Refused != "" {
			t.Errorf("address %s refused: %s", listed.Expr, listed.Refused)
		}
	}
	const uuid = "0123abcd-4567-4def-89ab-0123456789ab"
	for _, c := range []struct{ kept, secret, after string }{
		{"https://chat.example.com/hooks/AbCdEfGhIjKlMnOpQ/", "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789AbCdEfGhIjKl", ""},
		{"https://mattermost.example.com/hooks/", "abcdefghijklmn0123456789ab", ""},
		{"https://hooks.zapier.com/hooks/catch/1234567/", "abc1def", "/"},
		{"https://hooks.zapier.com/hooks/standard/1234567/", "0a1b2c3d4e5f", "/"},
		{"https://hook.eu1.make.com/", "abcdefghijklmnopqrstuvwxyz012345", ""},
		{"https://maker.ifttt.com/trigger/agent_event/with/key/", "dAbCdEfGhIjKlMnOpQrStU", ""},
		{"https://maker.ifttt.com/trigger/agent_event/json/with/key/", "dAbCdEfGhIjKlMnOpQrStU", "?value1=x"},
		{"https://hooks.nabu.casa/", "gAAAAABkAbCdEfGhIjKlMnOpQrStUvWxYz", ""},
		{"https://n8n.example.com/webhook/", uuid, ""},
		{"https://n8n.example.com/webhook-test/", uuid, ""},
		{"https://", "eo1abcd2efgh3ij", ".m.pipedream.net/agent"},
		{"https://open.feishu.cn/open-apis/bot/v2/hook/", uuid, ""},
		{"https://open.larksuite.com/open-apis/bot/v2/hook/", uuid, ""},
		{"https://hc-ping.com/", uuid, ""},
		{"https://hc-ping.com/", "aBcDeFgHiJkLmNoPqRsTuV", "/agent-events"},
		{"https://uptime.betterstack.com/api/v1/heartbeat/", "aBcDeFgHiJkLmNoPqRsTuVwX", ""},
		{"https://webhook.site/", uuid, ""},
	} {
		address := c.kept + c.secret + c.after
		got := redact.Text("", "posting to "+address+" now", redact.Mode{Force: true})
		if strings.Contains(got, c.secret) || !strings.Contains(got, c.kept) || !strings.HasSuffix(got, c.after+" now") {
			t.Errorf("%s masked as %q, want %s kept and its secret masked", address, got, c.kept)
		}
		said := security.Keyless(config.Setting{Key: URL, Default: "", Starts: []string{"https://", "http://"}}, address)
		if strings.Contains(said, c.secret) {
			t.Errorf("the settings say %s as %q", address, said)
		}
	}
	for _, address := range []string{
		"https://example.com/hooks/icebath",
		"https://mattermost.example.com/hooks/abc",
		"https://n8n.example.com/webhook/agent-events",
		"https://homeassistant.local:8123/api/webhook/",
		"https://example.com/api/webhook/deliveries",
		"https://example.com/api/push/notifications",
		"https://hc-ping.com/",
		"https://healthchecks.io/docs/http_api/",
		"https://pipedream.com/docs/workflows",
		"https://maker.ifttt.com/",
		"https://hooks.zapier.com/",
		"https://webhook.site/#!/view",
	} {
		if got := redact.Text("", "posting to "+address+" now", redact.Mode{Force: true}); got != "posting to "+address+" now" {
			t.Errorf("%s masked as %q, want it left as written", address, got)
		}
	}
}
