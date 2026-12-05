package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	telegramconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
)

// What the bot answers a post handed to it from another address of this icebath, such as that of the HTTP API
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
	// A bot that asks Telegram for its messages takes no posts, whoever sends them
	asking, _, _ := connected(t, &fake{t: t})
	if status, said := handed(asking, update, ""); status != http.StatusNotFound || !strings.Contains(said, "does not accept posts") {
		t.Errorf("a bot that asks for its messages answered a post with %d %q", status, said)
	}
	// One that has Telegram post them takes the posts at the address it gave Telegram, with nothing listening of its own
	api := &fake{t: t}
	posting, heard, _ := set(t, api, map[string]any{telegramconfig.WebhookURL: "https://bot.example.com/api/platforms/telegram/events",
		telegramconfig.WebhookListen: "", telegramconfig.WebhookSecret: "s3cret"})
	hooks := api.of("setWebhook")
	if len(hooks) != 1 || hooks[0].params["url"] != "https://bot.example.com/api/platforms/telegram/events" || hooks[0].params["secret_token"] != "s3cret" {
		t.Fatalf("Telegram was told to post as %+v", hooks)
	}
	if status, said := handed(posting, update, "wrong"); status != http.StatusForbidden {
		t.Errorf("a post with the wrong secret gave %d %q", status, said)
	}
	if status, said := handed(posting, "not json", "s3cret"); status != http.StatusBadRequest {
		t.Errorf("a post that is no update gave %d %q", status, said)
	}
	if status, said := handed(posting, update, "s3cret"); status != http.StatusOK {
		t.Fatalf("a post of Telegram's gave %d %q", status, said)
	}
	if message := heard.Next(t); message.ID != "8" || message.Text != "posted" || message.From.Name != "Ada" {
		t.Errorf("the posted message came as %+v", message)
	}
}
