package gateway

import (
	"slices"
	"testing"

	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// TestSendersAnswerForAChatSenderByTheirChatAsItIsNow verifies what the gateway answers for a command a chat sender scheduled: the
// chat app of the session's chat, every command while the chat restricts none, the sender's own list and the admin refusal once it
// does, every command for a command admin, the least any sender gets while the chat app is not connected, and no answer for an
// icebath bot or a session no chat is linked to.
func TestSendersAnswerForAChatSenderByTheirChatAsItIsNow(t *testing.T) {
	g, link, _, _, cfg := routed(t)
	senders := &Senders{Gateway: g}
	session := talk(t, g, link, wrote(Chat{ID: "u1", Kind: Direct}, "u1", "hi"))
	member, admin := tools.Author{ID: "u1", Name: "Person u1"}, tools.Author{ID: "u2", Name: "Person u2"}
	allowed, fronts := senders.Allows(g.ctx, cfg, session, member)
	if !fronts || allowed.Platform != "testapp" || allowed.Commands != nil {
		t.Fatalf("Allows in a chat without command restrictions = %+v, %v; want every command on testapp", allowed, fronts)
	}
	// The test connection vouches for no direct chat as one person's, so the session is not the sender's alone.
	if allowed.Guarded != loosenShared {
		t.Fatalf("guard in a direct chat nothing vouches for = %q, want %q", allowed.Guarded, loosenShared)
	}
	section := gatewayconfig.Platform("testapp")
	if err := cfg.Set(accessconfig.Of(section, accessconfig.CommandAdmins), []string{"u2"}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(accessconfig.Of(section, accessconfig.UserCommands), []string{"/status"}); err != nil {
		t.Fatal(err)
	}
	allowed, fronts = senders.Allows(g.ctx, cfg, session, member)
	if !fronts || allowed.Platform != "testapp" || !slices.Equal(allowed.Commands, []string{"help", "whoami", "status"}) ||
		allowed.Guarded != loosenAdmin {
		t.Fatalf("Allows for a restricted sender = %+v, %v; want help, whoami and status under the admin refusal", allowed, fronts)
	}
	if allowed, fronts := senders.Allows(g.ctx, cfg, session, admin); !fronts || allowed.Commands != nil {
		t.Fatalf("Allows for a command admin = %+v, %v; want every command", allowed, fronts)
	}
	if allowed, fronts := senders.Allows(g.ctx, cfg, session, tools.Author{ID: tools.BotID("profile-b", "host-b"), Bot: true}); fronts {
		t.Fatalf("Allows for an icebath bot = %+v, want no answer", allowed)
	}
	if allowed, fronts := senders.Allows(g.ctx, cfg, "session-nobody-chats-in", member); fronts {
		t.Fatalf("Allows for a session no chat is linked to = %+v, want no answer", allowed)
	}
	g.mu.Lock()
	delete(g.links, linkKey{"default", "testapp"})
	g.mu.Unlock()
	allowed, fronts = senders.Allows(g.ctx, cfg, session, admin)
	if !fronts || allowed.Platform != "testapp" || !slices.Equal(allowed.Commands, []string{"help", "whoami"}) || allowed.Guarded == "" {
		t.Fatalf("Allows while the chat app is not connected = %+v, %v; want help and whoami only, guarded", allowed, fronts)
	}
}
