package gateway

import (
	"slices"
	"testing"

	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	connectorconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/connector/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/connector/wire"
)

// TestBotTableReadsEitherSpelling verifies that the shared bot table reads the connector's camelCase fields (botId, waNumber) the same
// as the snake_case ones, so every fronted chat app announces its bot ID.
func TestBotTableReadsEitherSpelling(t *testing.T) {
	cfg := gatewaytest.Config(t, connectorconfig.Register, map[string]any{
		connectorconfig.Platforms: []string{"discord", "whatsapp", "telegram"},
		connectorconfig.Bots: map[string]any{
			"discord":  map[string]any{"botId": "bot-111"},
			"whatsapp": map[string]any{"botId": "bot-222", "waNumber": "+1 555 0100"},
			"telegram": map[string]any{"bot_id": "bot-333", "username": "@ice_bot", "phone": ""},
		},
	})
	s := read(cfg)
	want := map[string]wire.Bot{
		"discord":  {ID: "bot-111"},
		"whatsapp": {ID: "bot-222", Phone: "+1 555 0100"},
		"telegram": {ID: "bot-333", Username: "@ice_bot"},
	}
	for platform, bot := range want {
		if s.bots[platform] != bot {
			t.Errorf("bot for %s = %+v, want %+v", platform, s.bots[platform], bot)
		}
	}
	announced := []wire.Identity{{Platform: "discord", Bot: "bot-111"}, {Platform: "whatsapp", Bot: "bot-222"},
		{Platform: "telegram", Bot: "bot-333"}}
	if !slices.Equal(s.identities, announced) {
		t.Errorf("identities = %+v, want %+v", s.identities, announced)
	}
}

// TestRelevanceKeepsTheMentionGate verifies that declaring mention-free chats or bot admission keeps group mention gating on unless
// the operator turned it off, and that nothing configured declares nothing.
func TestRelevanceKeepsTheMentionGate(t *testing.T) {
	key := func(name string) string { return accessconfig.Of(connectorconfig.Key, name) }
	if got := relevance(gatewaytest.Config(t, connectorconfig.Register, nil), "discord", 1); got != nil {
		t.Errorf("relevance with nothing configured = %+v, want nil", got)
	}
	for name, values := range map[string]map[string]any{
		"free chats": {key(accessconfig.FreeChats): []string{"discord/chan-1"}},
		"bots":       {key(accessconfig.AllowBots): accessconfig.BotsMentions},
	} {
		got := relevance(gatewaytest.Config(t, connectorconfig.Register, values), "discord", 1)
		if got == nil || !got.RequireAddress {
			t.Errorf("relevance with %s = %+v, want mentions required", name, got)
		}
	}
	got := relevance(gatewaytest.Config(t, connectorconfig.Register, map[string]any{key(accessconfig.RequireMention): false,
		key(accessconfig.FreeChats): []string{"discord/chan-1"}}), "discord", 1)
	if got == nil || got.RequireAddress || !slices.Equal(got.FreeScopes, []string{"chan-1"}) {
		t.Errorf("relevance with mentions turned off = %+v, want no mention gate", got)
	}
}
