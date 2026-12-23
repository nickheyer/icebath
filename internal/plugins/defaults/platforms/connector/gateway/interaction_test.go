package gateway

import (
	"regexp"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	connectorconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/connector/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/connector/wire"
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

// TestCommandShapedMatchesDiscordNames verifies commandShaped accepts exactly the names ^[-_\p{Ll}\p{Lo}\p{N}]{1,32}$ accepts.
func TestCommandShapedMatchesDiscordNames(t *testing.T) {
	shape := regexp.MustCompile(`^[-_\p{Ll}\p{Lo}\p{N}]{1,32}$`)
	for name, want := range map[string]bool{
		"ask":                   true,
		"x1_-":                  true,
		"café":                  true,
		"日本":                    true,
		"٣":                     true,
		strings.Repeat("a", 32): true,
		"":                      false,
		"Ask":                   false,
		"bad name":              false,
		"ǅ":                     false,
		"a\n":                   false,
		"\xff":                  false,
		strings.Repeat("a", 33): false,
		strings.Repeat("é", 33): false,
	} {
		if got := commandShaped(name); got != want || got != shape.MatchString(name) {
			t.Errorf("commandShaped(%q) = %t, want %t (pattern %t)", name, got, want, shape.MatchString(name))
		}
	}
}

// TestPromptTokensAndOptionIDs verifies callback tokens and option IDs stay within the connector codec's alphabet.
func TestPromptTokensAndOptionIDs(t *testing.T) {
	if prompt, option, ok := token("hp1:a.b-c_d:o1"); !ok || prompt != "a.b-c_d" || option != "o1" {
		t.Errorf("token(hp1:a.b-c_d:o1) = %q, %q, %t, want a.b-c_d, o1, true", prompt, option, ok)
	}
	for _, custom := range []string{"hp2:abc:yes", "hp1:abc", "hp1:a b:yes", "hp1::yes", "hp1:abc:" + strings.Repeat("y", 33)} {
		if prompt, option, ok := token(custom); ok {
			t.Errorf("token(%q) = %q, %q, true, want false", custom, prompt, option)
		}
	}
	for _, c := range []struct {
		data string
		i    int
		used map[string]string
		want string
	}{
		{"approve:once", 0, map[string]string{}, "once"},
		{"pick:has space", 2, map[string]string{}, "o2"},
		{"once", 1, map[string]string{"once": "approve:once"}, "o1"},
	} {
		if got := optionID(c.data, c.i, c.used); got != c.want {
			t.Errorf("optionID(%q, %d) = %q, want %q", c.data, c.i, got, c.want)
		}
	}
}

// TestAddressNamespacesChats verifies delivery targets keep their chat app namespace only for a well-formed chat app name.
func TestAddressNamespacesChats(t *testing.T) {
	for text, want := range map[string]gateway.Chat{
		"discord/123":              {ID: "discord/123"},
		"telegram/-100:7":          {ID: "telegram/-100", Thread: "7"},
		"Bad App/1":                {ID: "Bad App/1"},
		"matrix/!room:example.org": {ID: "matrix/!room:example.org"},
	} {
		if got := address(text); got != want {
			t.Errorf("address(%q) = %+v, want %+v", text, got, want)
		}
	}
}

// TestChatAppTables verifies the Slack link check, the Telegram reaction swaps, and the button style hints.
func TestChatAppTables(t *testing.T) {
	for text, want := range map[string]bool{"plain words": false, "see http://example.com": true, "[docs](https://example.com)": true,
		"<https://example.com|docs>": true} {
		if got := linked().MatchString(text); got != want {
			t.Errorf("linked().MatchString(%q) = %t, want %t", text, got, want)
		}
	}
	if marks := telegramMarks(); len(marks) != 2 || marks["✅"] != "👍" || marks["❌"] != "👎" {
		t.Errorf("telegramMarks() = %v, want ✅ to 👍 and ❌ to 👎", marks)
	}
	if hints := styles(); len(hints) != 3 || hints[gateway.ButtonGo] != "success" || hints[gateway.ButtonMain] != "primary" ||
		hints[gateway.ButtonStop] != "danger" {
		t.Errorf("styles() = %v, want go success, main primary, stop danger", hints)
	}
}
