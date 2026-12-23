package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	telegramconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
)

// Dispatch a simulated webhook POST directly to conn's gateway.Webhook handler.
func handed(conn gateway.Connection, body, secret string) (int, string) {
	request := httptest.NewRequest(http.MethodPost, "/api/platforms/telegram/events", strings.NewReader(body))
	if secret != "" {
		request.Header.Set("X-Telegram-Bot-Api-Secret-Token", secret)
	}
	answer := httptest.NewRecorder()
	conn.(gateway.Webhook).Posted(answer, request)
	return answer.Code, answer.Body.String()
}

func TestPostsHandedToTheBot(t *testing.T) {
	update := `{"update_id":20,"message":{"message_id":8,"date":1700000000,"text":"posted","chat":{"id":77,"type":"private","first_name":"Ada"},
		"from":{"id":77,"first_name":"Ada"}}}`
	// Long-polling connections reject webhook requests.
	asking, _, _ := connected(t, &fake{t: t})
	if status, said := handed(asking, update, ""); status != http.StatusNotFound || !strings.Contains(said, "does not accept webhook requests") {
		t.Errorf("polling bot webhook response = %d %q, want 404", status, said)
	}
	// Webhook-configured connections verify the secret header without binding a dedicated listener when WebhookListen is empty.
	api := &fake{t: t}
	posting, heard, _ := set(t, api, map[string]any{telegramconfig.WebhookURL: "https://bot.example.com/api/platforms/telegram/events",
		telegramconfig.WebhookListen: "", telegramconfig.WebhookSecret: "s3cret"})
	hooks := api.of("setWebhook")
	if len(hooks) != 1 || hooks[0].params["url"] != "https://bot.example.com/api/platforms/telegram/events" || hooks[0].params["secret_token"] != "s3cret" {
		t.Fatalf("setWebhook calls = %+v", hooks)
	}
	if status, said := handed(posting, update, "wrong"); status != http.StatusForbidden {
		t.Errorf("wrong secret status = %d %q, want 403", status, said)
	}
	if status, said := handed(posting, "not json", "s3cret"); status != http.StatusBadRequest {
		t.Errorf("invalid JSON status = %d %q, want 400", status, said)
	}
	if status, said := handed(posting, update, "s3cret"); status != http.StatusOK {
		t.Fatalf("valid webhook status = %d %q, want 200", status, said)
	}
	if message := heard.Next(t); message.ID != "8" || message.Text != "posted" || message.From.Name != "Ada" {
		t.Errorf("received message = %+v", message)
	}
}
