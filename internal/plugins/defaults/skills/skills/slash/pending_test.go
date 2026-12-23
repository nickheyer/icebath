package slash

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	coreserver "github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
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

// TestApprovalOffNeedsASenderWhoMayLowerAProtection verifies that /skills approval off (and mode off, in every word and letter case that
// means off) leaves skill changes waiting for approval when its sender may not lower a protection (tools.GuardOf): a client icebath
// cannot verify, and a listed approver in a shared chat; and when a ticket does not carry CanLower, as a write of skills.write_approval
// through ConfigService.Set does; while turning approval on is refused to none of them and the person at an icebath window turns it off.
func TestApprovalOffNeedsASenderWhoMayLowerAProtection(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	approvalsconfig.Register(cfg, func(*config.Config) []config.Option { return nil })
	skillsconfig.Register(cfg, func(*config.Config) []config.Option { return nil }, func() []config.Option { return nil })
	ticket := servertest.Ticketed(t, cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := cfg.Set(approvalsconfig.Approvers, []string{"u1"}); err != nil {
		t.Fatal(err)
	}
	// The rule is the command's, so the command is run as the registry gives it.
	command := registered(t, &commands{skills: &skills.Registry{}, earlier: &slash.Registry{}}, cfg, "skills")
	run := func(ctx context.Context, platform, argument string) (string, error) {
		return command.Run(ctx, &slash.Call{Config: cfg, Platform: platform, Argument: argument})
	}
	ctx := context.Background()
	if said, err := run(ctx, "tui", "approval on"); err != nil || !skillsconfig.Approval(cfg) {
		t.Fatalf("/skills approval on at an icebath window = %q, %v, approval %v", said, err, skillsconfig.Approval(cfg))
	}
	const shared = "This session answers everyone in this chat, so a protection cannot be turned off for all of them from here."
	callers := map[string]struct {
		ctx      context.Context
		platform string
	}{
		"a client icebath cannot verify":     {tools.WithGuard(ctx, "icebath cannot verify that you started this client."), "tui"},
		"a listed approver in a shared chat": {tools.WithGuard(tools.WithAuthor(ctx, tools.Author{ID: "u1", Name: "Ann"}), shared), "chatapp-a"},
	}
	for who, caller := range callers {
		for _, argument := range []string{"approval off", "approval OFF", "approval false", "approval no", "mode off"} {
			said, err := run(caller.ctx, caller.platform, argument)
			want := "/skills " + strings.ToLower(argument) + " lets the agent change skills without asking, so it was not run. " +
				tools.GuardOf(caller.ctx)
			if err == nil || err.Error() != want {
				t.Errorf("/skills %s from %s = %q, %v, want %q", argument, who, said, err, want)
			}
			if !skillsconfig.Approval(cfg) {
				t.Fatalf("/skills %s from %s turned approval off", argument, who)
			}
		}
		if said, err := run(caller.ctx, caller.platform, "approval on"); err != nil || !skillsconfig.Approval(cfg) {
			t.Errorf("/skills approval on from %s = %q, %v, want approval left on", who, said, err)
		}
	}
	// The check runs on the test server's request goroutine, so it reports with Errorf, never Fatal.
	ticket("default", coreserver.PurposeNativeHTTP, coreserver.ScopeProfile, func(ctx context.Context) {
		if said, err := run(ctx, "tui", "approval off"); err == nil ||
			!strings.Contains(err.Error(), "does not carry the grant "+coreserver.CanLower) {
			t.Errorf("/skills approval off through a ticket without CanLower = %q, %v, want it refused", said, err)
		}
		if said, err := run(ctx, "tui", "mode ON"); err != nil {
			t.Errorf("/skills mode ON through a ticket without CanLower = %q, %v, want it run", said, err)
		}
	})
	if !skillsconfig.Approval(cfg) {
		t.Fatal("/skills approval off through a ticket without CanLower turned approval off")
	}
	if said, err := run(ctx, "tui", "approval off"); err != nil || skillsconfig.Approval(cfg) {
		t.Errorf("/skills approval off at an icebath window = %q, %v, approval %v, want it off", said, err, skillsconfig.Approval(cfg))
	}
}
