package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	chatconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/googlechat/config"
)

func TestGoogleChatPostsAtAnotherAddress(t *testing.T) {
	// Pub/Sub-only apps reject incoming HTTP webhook requests.
	_, _, queued, _ := connected(t, map[string]any{chatconfig.Subscription: "s"})
	answer := httptest.NewRecorder()
	gateway.Webhook(queued).Posted(answer, httptest.NewRequest(http.MethodPost, "/api/platforms/googlechat/events", strings.NewReader("{}")))
	if answer.Code != http.StatusNotFound || !strings.Contains(answer.Body.String(), "does not accept HTTP posts") {
		t.Errorf("Pub/Sub-only app returned %d %q", answer.Code, answer.Body)
	}
	// Webhook apps mounted on the shared HTTP API do not open a standalone listener.
	audience := "https://bot.example.com/api/platforms/googlechat/events"
	api, _, a, heard := connected(t, map[string]any{chatconfig.EventsAudience: audience, chatconfig.EventsListen: ""})
	if a.address != "" {
		t.Fatalf("expected empty standalone listener address, got %q", a.address)
	}
	ada := map[string]any{"name": "users/111", "displayName": "Ada", "email": "ada@example.com", "type": "HUMAN"}
	event, _ := json.Marshal(map[string]any{"chat": map[string]any{"user": ada, "messagePayload": map[string]any{
		"space":   map[string]any{"name": "spaces/DM", "spaceType": "DIRECT_MESSAGE"},
		"message": map[string]any{"name": "spaces/DM/messages/m9", "sender": ada, "text": "over the API"}}}})
	hand := func(token string) int {
		request := httptest.NewRequest(http.MethodPost, "/p/default/api/platforms/googlechat/events", bytes.NewReader(event))
		request.Header.Set("Authorization", "Bearer "+token)
		answer := httptest.NewRecorder()
		a.Posted(answer, request)
		return answer.Code
	}
	if status := hand("not a token"); status != http.StatusUnauthorized {
		t.Errorf("unsigned request returned status %d, want 401", status)
	}
	token, err := wire.Sign(wire.Claims{"iss": "https://accounts.google.com", "aud": audience, "email": chatconfig.DefaultSigner, "email_verified": true,
		"exp": time.Now().Add(time.Hour).Unix()}, api.key, "g1")
	if err != nil {
		t.Fatal(err)
	}
	if status := hand(token); status != http.StatusOK {
		t.Fatalf("valid Google Chat post returned status %d, want 200", status)
	}
	if got := heard.Next(t); got.ID != "spaces/DM/messages/m9" || got.Text != "over the API" {
		t.Errorf("unexpected posted message: %+v", got)
	}
}
