package gateway

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	connectorconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/connector/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/connector/wire"
)

// TestUnadmittedInteractionLearnsNothing verifies that a Discord interaction from a sender this agent never admitted neither learns
// the chat's routing nor attests it as a destination, and that the same interaction from an admitted sender does both.
func TestUnadmittedInteractionLearnsNothing(t *testing.T) {
	cfg := gatewaytest.Config(t, connectorconfig.Register, map[string]any{connectorconfig.Platforms: []string{"discord"}})
	registry := new(gateway.Registry)
	apps := Register(registry)
	link, heard := gatewaytest.Link(t, cfg, registry.Platforms(nil)[0])
	p := apps.state(link.Profile())
	p.memory = recall(link.Folder(), link.Log())
	c := open(link, apps, p, read(cfg), wire.Credentials{})
	t.Cleanup(c.cancel)
	forward := wire.Forward{Platform: "discord", Method: "POST", Path: "/interactions", Body: []byte(`{"type":2,"id":"i1",` +
		`"guild_id":"g1","channel_id":"ch1","member":{"user":{"id":"u9","username":"mallory"}},` +
		`"data":{"name":"ask","options":[{"type":3,"name":"q","value":"hi"}]}}`)}
	learned := func() bool {
		c.mu.Lock()
		_, routed := c.routes.get("discord/ch1")
		c.mu.Unlock()
		return routed || p.memory.attests("discord/ch1")
	}
	took := 0
	c.forwarded(forward, func(error) { took++ })
	if took != 1 || learned() {
		t.Fatalf("an unadmitted interaction was taken %d times and learned the chat: %v", took, learned())
	}
	select {
	case stray := <-heard.Messages:
		t.Fatalf("an unadmitted interaction reached the gateway: %+v", stray)
	default:
	}
	apps.admit(p, "u9")
	c.forwarded(forward, func(error) { took++ })
	got := heard.Next(t)
	if got.Text != "/ask hi" || got.Chat.ID != "discord/ch1" || !learned() {
		t.Errorf("admitted interaction = %+v, learned %v, want it delivered and learned", got, learned())
	}
	c.mu.Lock()
	route, _ := c.routes.get("discord/ch1")
	c.mu.Unlock()
	if route.Platform != "discord" || route.Scope != "g1" || route.User != "u9" {
		t.Errorf("learned route = %+v", route)
	}
}
