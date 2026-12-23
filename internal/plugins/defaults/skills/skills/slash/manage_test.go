package slash

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/skills/server"
	coreserver "github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
)

// registered returns the command named name of c as the registry gives it, which holds the command's rules (Who).
func registered(t *testing.T, c *commands, cfg *config.Config, name string) slash.Command {
	t.Helper()
	registry := slash.New()
	registry.Register(c)
	command, _, ok := registry.Command(cfg, "/"+name)
	if !ok {
		t.Fatalf("/%s is not registered", name)
	}
	return command
}

// sent runs the command named name of c as the registry gives it, which holds the command's rules (Who), from platform.
func sent(t *testing.T, c *commands, cfg *config.Config, name, platform, argument string) (string, error) {
	t.Helper()
	return registered(t, c, cfg, name).Run(context.Background(), &slash.Call{Platform: platform, Config: cfg, Argument: argument})
}

// managing returns /skills and /bundles over the test's own settings folder, with the skill notes in its profile, the verb layer
// SkillsService shares, the profile's skills scope, and a function that runs a check inside a request that a ticket without CanLower
// authenticated.
func managing(t *testing.T) (*commands, *config.Config, *skills.Scope, func(func(context.Context))) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	skillsconfig.Register(cfg, func(*config.Config) []config.Option { return nil }, func() []config.Option { return nil })
	ticket := servertest.Ticketed(t, cfg)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	skillset := &skills.Registry{}
	c := &commands{skills: skillset, earlier: &slash.Registry{}, verbs: server.NewVerbs(nil, nil)}
	scope := skillset.Scope(cfg, "")
	folder := filepath.Join(scope.Dir(), "notes")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "SKILL.md"), []byte("---\nname: notes\ndescription: Keeps test notes.\n---\nBody.\n"),
		0o644); err != nil {
		t.Fatal(err)
	}
	return c, cfg, scope, func(run func(context.Context)) {
		t.Helper()
		ticket("default", coreserver.PurposeNativeHTTP, coreserver.ScopeProfile, run)
	}
}

// TestSkillsEnableAndDisableTurnASkillOnAndOff verifies that /skills disable and enable turn a skill off and on everywhere, or with
// --here for the caller's app under any of its names, through the verb layer that SkillsService.Toggle uses. A chat app cannot send
// them, --here from a session in no app changes nothing, and a client with a ticket that lacks CanLower is refused both, the same
// refusal the Toggle procedure gives.
func TestSkillsEnableAndDisableTurnASkillOnAndOff(t *testing.T) {
	c, cfg, scope, ticketed := managing(t)
	ctx := context.Background()
	state := func(surface string) string {
		t.Helper()
		return scope.Standing(surface).State("notes", "notes")
	}
	run := func(ctx context.Context, platform, argument string) (string, error) {
		return c.answer(ctx, &slash.Call{Platform: platform, Config: cfg, Argument: argument})
	}
	if said, err := run(ctx, "web", "disable notes --here"); err != nil || state("webapp") != skills.OffHere || state("") != skills.On ||
		state("tui") != skills.On || !strings.Contains(said, "off in the web app") {
		t.Fatalf("/skills disable notes --here from a web client = %q, %v, state %q here, %q everywhere", said, err, state("webapp"),
			state(""))
	}
	if said, err := run(ctx, "webapp", "enable notes --here"); err != nil || state("webapp") != skills.On {
		t.Fatalf("/skills enable notes --here from a web client = %q, %v, state %q", said, err, state("webapp"))
	}
	if said, err := run(ctx, "tui", "disable notes"); err != nil || state("") != skills.Off || state("desktop") != skills.Off {
		t.Fatalf("/skills disable notes = %q, %v, state %q", said, err, state(""))
	}
	if said, err := run(ctx, "tui", "ENABLE notes"); err != nil || state("") != skills.On {
		t.Fatalf("/skills ENABLE notes = %q, %v, state %q", said, err, state(""))
	}
	if said, err := sent(t, c, cfg, "skills", "chatapp", "disable notes"); err == nil ||
		!strings.Contains(err.Error(), "so it runs only from an icebath client.") || state("") != skills.On {
		t.Errorf("/skills disable notes from a chat app = %q, %v, state %q, want it refused", said, err, state(""))
	}
	if said, err := run(ctx, "", "disable notes --here"); err == nil || state("") != skills.On {
		t.Errorf("/skills disable notes --here from a session in no app = %q, %v, state %q, want it refused", said, err, state(""))
	}
	ticketed(func(ctx context.Context) {
		for _, argument := range []string{"enable notes", "disable notes", "disable notes --here"} {
			said, err := run(ctx, "tui", argument)
			if connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "does not allow") {
				t.Errorf("/skills %s through a ticket without CanLower = %q, %v, want PermissionDenied", argument, said, err)
			}
		}
	})
	if state("") != skills.On || state("tui") != skills.On {
		t.Errorf("a refused /skills disable turned notes off: %q everywhere, %q in the terminal programs", state(""), state("tui"))
	}
}

// TestSkillsHubVerbsNeedTheStandingOfTheirProcedures verifies that each /skills verb that installs, updates, removes, resets or
// repairs skills, imports a snapshot or changes a tap refuses a client with a ticket that lacks the capability its SkillsService
// procedure needs, while listing still runs.
func TestSkillsHubVerbsNeedTheStandingOfTheirProcedures(t *testing.T) {
	c, cfg, _, ticketed := managing(t)
	// The rules are the command's, so the command is run as the registry gives it.
	command := registered(t, c, cfg, "skills")
	needs := map[string]string{"install some-skill": coreserver.CanLower, "update": coreserver.CanLock, "uninstall notes": coreserver.CanLock,
		"reset notes": coreserver.CanLock, "repair-official": coreserver.CanLock, "snapshot import kept.json": coreserver.CanLock,
		"tap add owner/repo": coreserver.CanLower}
	ticketed(func(ctx context.Context) {
		for argument, capability := range needs {
			said, err := command.Run(ctx, &slash.Call{Platform: "tui", Config: cfg, Argument: argument})
			if err == nil || !strings.Contains(err.Error(), "does not carry the grant "+capability) {
				t.Errorf("/skills %s through a ticket without %s = %q, %v, want it refused", argument, capability, said, err)
			}
		}
		if said, err := command.Run(ctx, &slash.Call{Platform: "tui", Config: cfg, Argument: "list"}); err != nil ||
			!strings.Contains(said, "`notes`") {
			t.Errorf("/skills list through a ticket = %q, %v, want notes listed", said, err)
		}
	})
}

// TestBundlesCreateRenameAndDeleteABundle verifies that /bundles create, rename and delete change bundles through the verbs that
// SkillsService.SaveBundle and DeleteBundle use: a rename moves the bundle in one call, a rename onto a command another bundle has
// changes nothing, and renaming a missing bundle is refused. A chat app can list and show bundles but cannot change them.
func TestBundlesCreateRenameAndDeleteABundle(t *testing.T) {
	c, cfg, scope, _ := managing(t)
	run := func(platform, argument string) (string, error) {
		return c.bundled(context.Background(), &slash.Call{Platform: platform, Config: cfg, Argument: argument})
	}
	bundle := func(name string) (skills.Bundle, bool) {
		t.Helper()
		b, ok, err := scope.Bundle(name)
		if err != nil {
			t.Fatal(err)
		}
		return b, ok
	}
	if said, err := run("tui", `create review notes --description "Read the notes"`); err != nil ||
		!strings.Contains(said, "Created /review") {
		t.Fatalf("/bundles create review notes = %q, %v", said, err)
	}
	if b, ok := bundle("review"); !ok || b.Description != "Read the notes" || !slices.Equal(b.Skills, []string{"notes"}) {
		t.Fatalf("bundle review after /bundles create = %+v, %v", b, ok)
	}
	if said, err := run("tui", "create triage notes"); err != nil {
		t.Fatalf("/bundles create triage notes = %q, %v", said, err)
	}
	if said, err := run("tui", "rename review triage"); err == nil || !strings.Contains(err.Error(), "already uses /triage") {
		t.Errorf("/bundles rename review triage = %q, %v, want it refused", said, err)
	}
	if _, ok := bundle("review"); !ok {
		t.Fatal("a refused rename removed review")
	}
	if said, err := run("tui", `rename review "Code Check"`); err != nil || !strings.Contains(said, "Renamed /review to /code-check.") {
		t.Fatalf("/bundles rename review \"Code Check\" = %q, %v", said, err)
	}
	if _, ok := bundle("review"); ok {
		t.Error("review is still a bundle after /bundles rename")
	}
	if b, ok := bundle("code-check"); !ok || b.Name != "Code Check" || b.Description != "Read the notes" ||
		!slices.Equal(b.Skills, []string{"notes"}) {
		t.Errorf("bundle code-check after /bundles rename = %+v, %v, want the skills and description of review", b, ok)
	}
	if said, err := sent(t, c, cfg, "bundles", "chatapp", "delete code-check"); err == nil ||
		!strings.Contains(err.Error(), "so it runs only from an icebath client.") {
		t.Errorf("/bundles delete from a chat app = %q, %v, want it refused", said, err)
	}
	if said, err := run("chatapp", "list"); err != nil || !strings.Contains(said, "`/code-check` Code Check") {
		t.Errorf("/bundles list from a chat app = %q, %v", said, err)
	}
	if said, err := run("chatapp", "show code-check"); err != nil || !strings.Contains(said, "Loads 1 skill: notes.") {
		t.Errorf("/bundles show code-check from a chat app = %q, %v", said, err)
	}
	if said, err := run("tui", "delete code-check"); err != nil || !strings.Contains(said, "Deleted the bundle") {
		t.Fatalf("/bundles delete code-check = %q, %v", said, err)
	}
	if _, ok := bundle("code-check"); ok {
		t.Error("code-check is still a bundle after /bundles delete")
	}
	if said, err := run("tui", "rename code-check other"); err == nil || !strings.Contains(err.Error(), "No bundle named code-check") {
		t.Errorf("/bundles rename on a deleted bundle = %q, %v, want it refused as missing", said, err)
	}
}
