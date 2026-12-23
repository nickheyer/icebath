package slash

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	curatorconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/curator/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/curator/server"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	coreserver "github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// curating returns /curator over a settings folder of the test's own holding the agent-made skill notes-a, a function reporting
// whether notes-a is locked, and one that runs a check inside a request a ticket without CanLock authenticated.
func curating(t *testing.T) (c commands, cfg *config.Config, scope *skills.Scope, locked func() bool, ticketed func(func(context.Context))) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg = config.New(filepath.Join(dir, "icebath"))
	curatorconfig.Register(cfg)
	skillsconfig.Register(cfg, func(*config.Config) []config.Option { return nil }, func() []config.Option { return nil })
	ticket := servertest.Ticketed(t, cfg)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(curatorconfig.BackupEnabled, false); err != nil {
		t.Fatal(err)
	}
	stores := &sessions.Registry{}
	host := runner.New(cfg, nil, stores, nil)
	skillset := &skills.Registry{}
	c = commands{curator: server.Register(&coreserver.Registry{}, cfg, skillset, &host.Registry, stores, nil, nil)}
	t.Cleanup(func() {
		_ = host.Close()
		cfg.Close()
	})
	scope = skillset.Scope(cfg, "")
	folder := filepath.Join(scope.Dir(), "notes-a")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "SKILL.md"), []byte("---\nname: notes-a\ndescription: Keeps test notes.\n---\nBody.\n"),
		0o644); err != nil {
		t.Fatal(err)
	}
	locked = func() bool {
		t.Helper()
		record, err := scope.Record("notes-a")
		if err != nil {
			t.Fatal(err)
		}
		return record != nil && record.Locked
	}
	return c, cfg, scope, locked, func(run func(context.Context)) {
		t.Helper()
		ticket("default", coreserver.PurposeNativeHTTP, coreserver.ScopeProfile, run)
	}
}

// TestASenderWhoMayNotLowerAProtectionDoesNotUnlockASkill verifies that /curator unlock, in any letter case, leaves a locked skill
// locked when its sender may not lower a protection (tools.GuardOf): a client icebath cannot verify, and a chat sender in a shared chat;
// while locking is refused to neither and the person at an icebath window unlocks it.
func TestASenderWhoMayNotLowerAProtectionDoesNotUnlockASkill(t *testing.T) {
	c, cfg, _, locked, _ := curating(t)
	ctx := context.Background()
	if said, err := c.answer(ctx, &slash.Call{Platform: "tui", Config: cfg, Argument: "lock notes-a"}); err != nil || !locked() {
		t.Fatalf("/curator lock notes-a at an icebath window = %q, %v, locked %v", said, err, locked())
	}
	const shared = "This session answers everyone in this chat, so a protection cannot be turned off for all of them from here."
	callers := map[string]struct {
		ctx      context.Context
		platform string
	}{
		"a client icebath cannot verify": {tools.WithGuard(ctx, "icebath cannot verify that you started this client."), "tui"},
		"a chat sender in a shared chat": {tools.WithGuard(tools.WithAuthor(ctx, tools.Author{ID: "user-a", Name: "User A"}), shared), "chatapp-a"},
	}
	for who, caller := range callers {
		for _, argument := range []string{"unlock notes-a", "UNLOCK notes-a"} {
			said, err := c.answer(caller.ctx, &slash.Call{Platform: caller.platform, Config: cfg, Argument: argument})
			if err == nil || err.Error() != tools.GuardOf(caller.ctx) {
				t.Errorf("/curator %s from %s = %q, %v, want it refused with the guard", argument, who, said, err)
			}
			if !locked() {
				t.Fatalf("/curator %s from %s unlocked the skill", argument, who)
			}
		}
	}
	// A chat sender holds no ticket, so locking, which a client nothing proves is the user waits for /confirm to do, is not held for it.
	chat := callers["a chat sender in a shared chat"]
	if said, err := c.answer(chat.ctx, &slash.Call{Platform: chat.platform, Config: cfg, Argument: "lock notes-a"}); err != nil ||
		!strings.Contains(said, "is locked") {
		t.Errorf("/curator lock notes-a from a chat sender in a shared chat = %q, %v, want the skill locked", said, err)
	}
	if said, err := c.answer(ctx, &slash.Call{Platform: "tui", Config: cfg, Argument: "unlock notes-a"}); err != nil || locked() {
		t.Fatalf("/curator unlock notes-a at an icebath window = %q, %v, locked %v, want it unlocked", said, err, locked())
	}
}

// TestCuratorSubcommandsThatCanChangeALockedSkillAreHeldToCanLock verifies that every /curator subcommand that changes a skill lock or
// can change a locked skill (run, undo, revert, lock, unlock, adopt, archive, restore, prune, purge, rollback) holds a client to CanLock
// (server.Demand), as the CuratorService procedure doing the same is held, before it changes anything, while what changes no lock (pin,
// status) is not held, and the person at an icebath window archives the skill.
func TestCuratorSubcommandsThatCanChangeALockedSkillAreHeldToCanLock(t *testing.T) {
	c, cfg, scope, locked, ticketed := curating(t)
	folder := filepath.Join(scope.Dir(), "notes-a")
	held := func(err error) bool {
		return connect.CodeOf(err) == connect.CodePermissionDenied && strings.Contains(err.Error(), "does not allow")
	}
	ticketed(func(ctx context.Context) {
		for _, argument := range []string{"run", "undo run-a", "revert change-a", "lock notes-a", "unlock notes-a", "adopt notes-a",
			"archive notes-a", "restore notes-a", "prune 30", "purge 30", "rollback", "ARCHIVE notes-a"} {
			if said, err := c.answer(ctx, &slash.Call{Platform: "tui", Config: cfg, Argument: argument}); !held(err) {
				t.Errorf("/curator %s through a ticket without CanLock = %q, %v, want PermissionDenied", argument, said, err)
			}
		}
		for _, argument := range []string{"pin notes-a", "status"} {
			if said, err := c.answer(ctx, &slash.Call{Platform: "tui", Config: cfg, Argument: argument}); err != nil {
				t.Errorf("/curator %s through a ticket without CanLock = %q, %v, want it run", argument, said, err)
			}
		}
	})
	if locked() {
		t.Fatal("a refused /curator lock locked the skill")
	}
	if _, err := os.Stat(filepath.Join(folder, "SKILL.md")); err != nil {
		t.Fatalf("a refused /curator subcommand moved the skill: %v", err)
	}
	if said, err := c.answer(context.Background(), &slash.Call{Platform: "tui", Config: cfg, Argument: "archive notes-a"}); err != nil {
		t.Fatalf("/curator archive notes-a at an icebath window = %q, %v, want it archived", said, err)
	}
	if _, err := os.Stat(filepath.Join(folder, "SKILL.md")); !os.IsNotExist(err) {
		t.Fatalf("after /curator archive notes-a at an icebath window the skill is still in place: %v", err)
	}
}

// TestCuratorComparesAndDropsASnapshot verifies that /curator skills lists the profile's skills, /curator compare shows what changed
// since a snapshot through the same code SnapshotDiff runs, and /curator drop deletes the snapshot through the same code RemoveSnapshot
// runs, held to CanLock like that procedure.
func TestCuratorComparesAndDropsASnapshot(t *testing.T) {
	c, cfg, scope, _, ticketed := curating(t)
	run := func(ctx context.Context, argument string) (string, error) {
		return c.answer(ctx, &slash.Call{Platform: "tui", Config: cfg, Argument: argument})
	}
	ctx := context.Background()
	if said, err := run(ctx, "skills"); err != nil || !strings.Contains(said, "`notes-a`") {
		t.Fatalf("/curator skills = %q, %v, want notes-a listed", said, err)
	}
	if said, err := run(ctx, "backup before the edit"); err != nil {
		t.Fatalf("/curator backup = %q, %v", said, err)
	}
	snaps, err := c.curator.Snapshots(cfg)
	if err != nil || len(snaps) != 1 {
		t.Fatalf("snapshots after /curator backup = %v, %v, want one", snaps, err)
	}
	id := snaps[0].ID
	if err := os.WriteFile(filepath.Join(scope.Dir(), "notes-a", "SKILL.md"),
		[]byte("---\nname: notes-a\ndescription: Keeps test notes.\n---\nChanged.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	said, err := run(ctx, "compare "+id)
	if err != nil || !strings.Contains(said, "`notes-a/SKILL.md`") || !strings.Contains(said, "snapshot "+id+" and the current skills") {
		t.Fatalf("/curator compare %s = %q, %v, want notes-a/SKILL.md changed since the snapshot", id, said, err)
	}
	ticketed(func(ctx context.Context) {
		if said, err := run(ctx, "drop "+id); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("/curator drop through a ticket without CanLock = %q, %v, want PermissionDenied", said, err)
		}
	})
	if said, err := run(ctx, "drop "+id); err != nil || said != "Removed snapshot "+id+"." {
		t.Fatalf("/curator drop %s = %q, %v", id, said, err)
	}
	if said, err := run(ctx, "compare "+id); err == nil {
		t.Errorf("/curator compare after the drop = %q, want it refused", said)
	}
}
