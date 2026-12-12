package slash

import (
	"context"
	"testing"

	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// Only the verbs that apply, drop or re-gate pending skill changes are settling ones.
func TestOnlySettlingVerbsNeedAnApprover(t *testing.T) {
	for verb, words := range map[string][]string{"approve": {"all"}, "apply": {"c1"}, "reject": {"c1"}, "deny": {"c1"}, "drop": {"all"},
		"approval": {"off"}, "mode": {"on"}} {
		if !settles(verb, slash.Given{Words: words}) {
			t.Errorf("/skills %s %v was not counted as settling pending changes", verb, words)
		}
	}
	for _, verb := range []string{"", "pending", "diff", "approval", "mode"} {
		if settles(verb, slash.Given{}) {
			t.Errorf("/skills %s without words was counted as settling pending changes", verb)
		}
	}
}

// A chat sender settles pending skill changes only when the profile lists them by ID as an approver.
func TestAChatSenderSettlesSkillChangesOnlyAsAListedApprover(t *testing.T) {
	cfg := config.New(t.TempDir())
	approvalsconfig.Register(cfg, func(*config.Config) []config.Option { return nil })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	sender := func(id string, bot bool) context.Context {
		return tools.WithAuthor(context.Background(), tools.Author{ID: id, Name: "Ann", Bot: bot})
	}
	local, chat := &slash.Call{Config: cfg, Platform: "tui"}, &slash.Call{Config: cfg, Platform: "chatapp"}
	if !trusted(context.Background(), local) {
		t.Fatal("the person at this computer was refused")
	}
	// The default approvers list is the wildcard, which names nobody.
	if trusted(sender("u1", false), chat) {
		t.Fatal("a chat sender was trusted under the approvers wildcard")
	}
	if err := cfg.Set(approvalsconfig.Approvers, []string{" u1 ", "bot:helper"}); err != nil {
		t.Fatal(err)
	}
	if !trusted(sender("u1", false), chat) {
		t.Fatal("a listed approver was refused")
	}
	for name, ctx := range map[string]context.Context{"an unlisted sender": sender("u2", false), "a bot": sender("bot:helper", true),
		"a call with no sender": context.Background()} {
		if trusted(ctx, chat) {
			t.Errorf("%s was trusted to settle pending skill changes", name)
		}
	}
}
