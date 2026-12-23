package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	feishuconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/feishu/config"
)

func TestFeishuPostsAtAnotherAddress(t *testing.T) {
	api := served(t)
	platform := gatewaytest.Platform(t, Register)
	connect := func(values map[string]any) *bot {
		settings := map[string]any{feishuconfig.AppID: "cli_1", feishuconfig.AppSecret: "SECRET", feishuconfig.Domain: api.url}
		for key, value := range values {
			settings[key] = value
		}
		link, _ := gatewaytest.Link(t, gatewaytest.Config(t, register, settings), platform)
		conn, err := platform.Connect(context.Background(), link)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn.(*bot)
	}
	hand := func(b *bot, body string) (int, string) {
		answer := httptest.NewRecorder()
		gateway.Webhook(b).Posted(answer, httptest.NewRequest(http.MethodPost, "/api/platforms/feishu/events", strings.NewReader(body)))
		return answer.Code, answer.Body.String()
	}
	// WebSocket-mode bots reject incoming webhook HTTP posts.
	if status, said := hand(connect(nil), `{"challenge":"c","token":"WORD","type":"url_verification"}`); status != http.StatusNotFound ||
		!strings.Contains(said, "does not accept webhook posts") {
		t.Errorf("WebSocket bot returned %d %q for webhook post", status, said)
	}
	// Webhook-mode bots without a dedicated listener accept events via the built-in API handler.
	posted := connect(map[string]any{feishuconfig.Connection: feishuconfig.Webhook, feishuconfig.WebhookListen: "", feishuconfig.VerificationToken: "WORD"})
	if posted.address != "" {
		t.Fatalf("expected empty listener address, got %q", posted.address)
	}
	if status, said := hand(posted, `{"challenge":"c-1","token":"WORD","type":"url_verification"}`); status != http.StatusOK || !strings.Contains(said, "c-1") {
		t.Errorf("URL verification returned %d %q", status, said)
	}
	if status, _ := hand(posted, `{"challenge":"c-1","token":"WRONG","type":"url_verification"}`); status/100 == 2 {
		t.Errorf("invalid verification token returned %d", status)
	}
}
