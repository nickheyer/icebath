package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	feishuconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/feishu/config"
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
	// A bot that hears over the connection it keeps open takes no posts, whoever sends them
	if status, said := hand(connect(nil), `{"challenge":"c","token":"WORD","type":"url_verification"}`); status != http.StatusNotFound ||
		!strings.Contains(said, "does not accept posts") {
		t.Errorf("a bot that hears over its own connection answered a post with %d %q", status, said)
	}
	// One that hears by posts takes those handed to it from the address of the HTTP API, with nothing listening of its own
	posted := connect(map[string]any{feishuconfig.Connection: feishuconfig.Webhook, feishuconfig.WebhookListen: "", feishuconfig.VerificationToken: "WORD"})
	if posted.address != "" {
		t.Fatalf("a bot with no address of its own listens at %q", posted.address)
	}
	if status, said := hand(posted, `{"challenge":"c-1","token":"WORD","type":"url_verification"}`); status != http.StatusOK || !strings.Contains(said, "c-1") {
		t.Errorf("the check of the address was answered %d %q", status, said)
	}
	if status, _ := hand(posted, `{"challenge":"c-1","token":"WRONG","type":"url_verification"}`); status/100 == 2 {
		t.Errorf("a post with the wrong word was answered %d", status)
	}
}
