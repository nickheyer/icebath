package access

import (
	"context"
	"strings"
	"testing"

	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// TestStandingJudgesACommandByItsSender verifies that a command is the local user's only with no sender on a local surface, that a
// command with a sender is never local whichever surface it is called with, that an approver is recognized by the sender's own ID
// in a direct chat rather than by the chat's stored peer, and that a guard refuses a change and nothing else.
func TestStandingJudgesACommandByItsSender(t *testing.T) {
	a, cfg, _, _ := setup(t)
	set(t, cfg, accessconfig.Admins, []string{"telegram:111"})
	ctx := context.Background()
	approver, member := tools.Author{ID: "111", Name: "Ann"}, tools.Author{ID: "222", Name: "Bo"}
	direct := &sessionsv1.Peer{ChatType: Direct, UserId: "111"}
	shared := &sessionsv1.Peer{ChatType: Group, UserId: "111"}
	cases := []struct {
		name            string
		ctx             context.Context
		platform        string
		peer            *sessionsv1.Peer
		local, approver bool
	}{
		{"the local user at a window", ctx, "tui", nil, true, false},
		{"the local user in a chat's session a window holds", ctx, "TUI", direct, true, false},
		{"a typed message with no sender ID in an approver's direct chat", ctx, "telegram", direct, false, true},
		{"a typed message with no sender ID in a group", ctx, "telegram", shared, false, false},
		{"an approver in a direct chat", tools.WithAuthor(ctx, approver), "telegram", direct, false, true},
		{"an approver in a group", tools.WithAuthor(ctx, approver), "telegram", shared, false, false},
		{"another sender in the approver's direct chat", tools.WithAuthor(ctx, member), "telegram", direct, false, false},
		{"a sender judged on a window's surface", tools.WithAuthor(ctx, approver), "tui", direct, false, false},
		{"a sender nobody placed", tools.WithAuthor(ctx, approver), "", direct, false, false},
		{"a bot", tools.WithAuthor(ctx, tools.Author{ID: tools.BotID("profile-b", ""), Bot: true}), "bots", direct, false, false},
	}
	for _, c := range cases {
		got := a.Standing(c.ctx, cfg, c.platform, c.peer)
		if got.Local != c.local || got.Approver != c.approver {
			t.Errorf("%s: local %v and approver %v, want %v and %v", c.name, got.Local, got.Approver, c.local, c.approver)
		}
		if err := got.Lowers("/pairing add", "changes who can reach the bot"); err != nil {
			t.Errorf("%s: a change with no guard was refused: %v", c.name, err)
		}
	}
	const why = "This session answers everyone in this chat."
	guarded := a.Standing(tools.WithGuard(tools.WithAuthor(ctx, approver), why), cfg, "telegram", direct)
	if !guarded.Approver {
		t.Fatal("a guard changed who the sender is")
	}
	err := guarded.Lowers("/pairing add", "changes who can reach the bot")
	if err == nil || !strings.Contains(err.Error(), why) || !strings.HasPrefix(err.Error(), "/pairing add changes who can reach the bot") {
		t.Fatalf("a guarded change = %v, want it refused with the change and the guard named", err)
	}
}
