package slash

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/memory"
	memoryconfig "github.com/lotekrelay/icebath/v2/internal/memory/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// TestJourneyKeepsOneKindOrTheNodesThatHoldTheWords verifies that /journey skills and /journey notes list the nodes of one kind,
// /journey find lists the nodes that hold every word and says so when none does, and the overview counts the timeline events under
// the server's names for their kinds.
func TestJourneyKeepsOneKindOrTheNodesThatHoldTheWords(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	if err := os.MkdirAll(filepath.Join(dir, "profiles", "default"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := config.New(dir)
	m := memory.New(cfg, nil, skills.New(cfg, nil, nil, nil))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	profiled := cfg.In("default")
	ctx := context.Background()
	for target, text := range map[string]string{memory.Notes: "Docker compose needs the v2 plugin.", memory.User: "Prefers short answers."} {
		if result, err := m.StoreOf(profiled).Add(ctx, target, text); err != nil || !result.OK() {
			t.Fatalf("adding a note to %s = %+v, %v", target, result, err)
		}
	}
	c := commands{memory: m}
	run := func(argument string) (string, error) {
		return c.journeyAnswer(ctx, &slash.Call{Platform: "tui", Config: profiled, Argument: argument})
	}
	said := func(argument string) string {
		t.Helper()
		answer, err := run(argument)
		if err != nil {
			t.Fatalf("/journey %s = %v", argument, err)
		}
		return answer
	}
	if notes := said("notes"); !strings.HasPrefix(notes, "**Notes**\n") || !strings.Contains(notes, "Notes: Docker compose") ||
		!strings.Contains(notes, "About you: Prefers short answers.") {
		t.Errorf("/journey notes = %q", notes)
	}
	if learned := said("skills"); learned != "No skills are on the journey yet." {
		t.Errorf("/journey skills = %q", learned)
	}
	if found := said("find COMPOSE"); !strings.Contains(found, "Docker compose") || strings.Contains(found, "short answers") {
		t.Errorf("/journey find COMPOSE = %q", found)
	}
	if none := said("find python"); !strings.HasPrefix(none, "No node holds every word of python.") {
		t.Errorf("/journey find python = %q", none)
	}
	if _, err := run("find"); err == nil || !strings.Contains(err.Error(), "Give the words") {
		t.Errorf("/journey find with no words = %v", err)
	}
	if overview := said(""); !strings.Contains(overview, "Notes written 2.") || !strings.Contains(overview, "Notes written: ") {
		t.Errorf("/journey = %q, want the events counted and listed under their kinds' names", overview)
	}
	// What rewrites the journey is the command's rule, so the command is run as the registry gives it.
	registry := slash.New()
	registry.Register(c)
	journey, _, ok := registry.Command(profiled, "/journey")
	if !ok {
		t.Fatal("/journey is not registered")
	}
	for argument, want := range map[string]string{
		"edit notes New text.": "/journey edit rewrites what the agent learned, so it runs only from an icebath client.",
		"delete notes confirm": "/journey delete notes confirm rewrites what the agent learned, so it runs only from an icebath client.",
		"rm notes confirm":     "/journey rm notes confirm rewrites what the agent learned, so it runs only from an icebath client.",
		"REMOVE notes Confirm": "/journey remove notes confirm rewrites what the agent learned, so it runs only from an icebath client.",
	} {
		if said, err := journey.Run(ctx, &slash.Call{Platform: "telegram", Config: profiled, Argument: argument}); err == nil ||
			err.Error() != want {
			t.Errorf("/journey %s from a chat app = %q, %v, want %q", argument, said, err, want)
		}
	}
	if said, err := journey.Run(ctx, &slash.Call{Platform: "telegram", Config: profiled, Argument: "notes"}); err != nil ||
		!strings.HasPrefix(said, "**Notes**\n") {
		t.Errorf("/journey notes from a chat app = %q, %v, want the notes listed", said, err)
	}
}

// settings creates a default profile Config in a temporary directory with memory settings registered.
func settings(t *testing.T, values map[string]any) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	memory.New(cfg, nil, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	return cfg.In("default").With(&config.Layer{Values: values})
}

// TestApprovalIsSaidAsTheGateReadsIt verifies /memory approval status text matches memory.Approval for booleans and strings.
func TestApprovalIsSaidAsTheGateReadsIt(t *testing.T) {
	for _, c := range []struct {
		value any
		on    bool
	}{
		{true, true}, {false, false}, {"yes", true}, {" On ", true}, {"ENABLED", true}, {"1", true}, {"true", true},
		{"maybe", false}, {"approve", false}, {"off", false},
	} {
		cfg := settings(t, map[string]any{memoryconfig.WriteApproval: c.value})
		said := state(cfg)
		asks := strings.HasPrefix(said, "Note changes require approval first")
		if asks != c.on || asks != memoryconfig.Approval(cfg) {
			t.Errorf("memory.write_approval %#v state = %q", c.value, said)
		}
	}
}

// TestAFlaggedChangeSaysWhatItsTextHolds verifies pending refusal messages for invisible-character and prompt-injection findings.
func TestAFlaggedChangeSaysWhatItsTextHolds(t *testing.T) {
	invisible := waits(memory.Result{Problem: memory.Flagged, Detail: "invisible_unicode_U+200B"})
	if !strings.HasPrefix(invisible, "The text contains invisible character U+200B, which can hide instructions. ") ||
		!strings.HasSuffix(invisible, "so it remains pending.") {
		t.Errorf("invisible-character pending refusal = %q", invisible)
	}
	pattern := waits(memory.Result{Problem: memory.Flagged, Detail: "read_secrets"})
	if !strings.HasPrefix(pattern, "The text matches read_secrets, a pattern that could steer the agent. ") ||
		!strings.HasSuffix(pattern, "so it remains pending.") {
		t.Errorf("pattern pending refusal = %q", pattern)
	}
}

// TestSetupNeedsACallerThatMayLowerAProtection verifies that /memory setup, which saves the memory service and its keys and can install
// a program, refuses a caller that may not lower a protection, such as a client icebath cannot verify, as MemoryService.Setup does,
// while the list of services stays open to it.
func TestSetupNeedsACallerThatMayLowerAProtection(t *testing.T) {
	cfg := settings(t, nil)
	m := memory.New(config.New(t.TempDir()), nil, nil)
	// The rule is the command's, so the command is run as the registry gives it.
	registry := slash.New()
	Register(registry, m)
	command, _, ok := registry.Command(cfg, "/memory")
	if !ok {
		t.Fatal("/memory is not registered")
	}
	const unproven = "icebath cannot verify that you started this client."
	ctx := tools.WithGuard(context.Background(), unproven)
	for _, argument := range []string{"setup off", "use none"} {
		said, err := command.Run(ctx, &slash.Call{Platform: "tui", Config: cfg, Argument: argument})
		if err == nil || !strings.Contains(err.Error(), unproven) {
			t.Errorf("/memory %s from an unverified client = %q, %v, want it refused", argument, said, err)
		}
	}
	if said, err := command.Run(ctx, &slash.Call{Platform: "tui", Config: cfg, Argument: "setup"}); err != nil || said == "" {
		t.Errorf("/memory setup with no service from an unverified client = %q, %v, want the services listed", said, err)
	}
	for _, argument := range []string{"setup off", "reset all confirm"} {
		said, err := command.Run(context.Background(), &slash.Call{Platform: "telegram", Config: cfg, Argument: argument})
		if err == nil || !strings.Contains(err.Error(), "so it runs only from an icebath client.") {
			t.Errorf("/memory %s from a chat app = %q, %v, want it refused", argument, said, err)
		}
	}
	// A connection whose ticket does not carry CanLower chooses no service, as MemoryService.Setup refuses it.
	held, ticket := ticketed(t)
	ticket(func(ctx context.Context) {
		for _, argument := range []string{"setup off", "use none"} {
			said, err := command.Run(ctx, &slash.Call{Platform: "tui", Config: held, Argument: argument})
			if err == nil || !strings.Contains(err.Error(), "does not carry the grant "+server.CanLower) {
				t.Errorf("/memory %s through a ticket without CanLower = %q, %v, want it refused", argument, said, err)
			}
		}
	})
}

// ticketed returns the settings of a folder of the test's own, with memory settings registered and its default profile in use, and a
// function that runs a check inside a request a ticket for that profile authenticated, which carries none of the interactive
// capabilities, such as server.CanLower.
func ticketed(t *testing.T) (*config.Config, func(check func(ctx context.Context))) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	memory.New(cfg, nil, nil)
	ticket := servertest.Ticketed(t, cfg)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return cfg, func(check func(ctx context.Context)) {
		t.Helper()
		ticket("default", server.PurposeNativeHTTP, server.ScopeProfile, check)
	}
}

// TestApprovalOffNeedsACallerThatMayLowerAProtection verifies that /memory approval off (and mode off, in every word and letter case
// that means off) leaves note changes waiting for approval when its sender may not lower a protection (tools.GuardOf), such as a chat
// sender in a shared chat, or when a ticket does not carry CanLower, as a write of memory.write_approval through ConfigService.Set
// does, while turning approval on is refused to nobody and the person at an icebath window turns it off.
func TestApprovalOffNeedsACallerThatMayLowerAProtection(t *testing.T) {
	cfg := settings(t, nil)
	// The rule is the command's, so the command is run as the registry gives it.
	registry := slash.New()
	Register(registry, memory.New(config.New(t.TempDir()), nil, nil))
	command, _, ok := registry.Command(cfg, "/memory")
	if !ok {
		t.Fatal("/memory is not registered")
	}
	ctx := context.Background()
	if said, err := command.Run(ctx, &slash.Call{Platform: "tui", Config: cfg, Argument: "approval on"}); err != nil ||
		!memoryconfig.Approval(cfg) {
		t.Fatalf("/memory approval on at an icebath window = %q, %v, approval %v", said, err, memoryconfig.Approval(cfg))
	}
	const why = "This session answers everyone in this chat, so a protection cannot be turned off for all of them from here."
	guarded := tools.WithGuard(tools.WithAuthor(ctx, tools.Author{ID: "user-a", Name: "User A"}), why)
	for _, argument := range []string{"approval off", "approval OFF", "approval false", "approval no", "mode off"} {
		said, err := command.Run(guarded, &slash.Call{Platform: "chatapp-a", Config: cfg, Argument: argument})
		want := "/memory " + strings.ToLower(argument) + " lets the agent change notes without asking, so it was not run. " + why
		if err == nil || err.Error() != want {
			t.Errorf("/memory %s from a sender who may not lower a protection = %q, %v, want %q", argument, said, err, want)
		}
		if !memoryconfig.Approval(cfg) {
			t.Fatalf("/memory %s from a sender who may not lower a protection turned approval off", argument)
		}
	}
	for _, argument := range []string{"approval yes", "mode ON"} {
		if said, err := command.Run(guarded, &slash.Call{Platform: "chatapp-a", Config: cfg, Argument: argument}); err != nil ||
			!memoryconfig.Approval(cfg) {
			t.Errorf("/memory %s from a sender who may not lower a protection = %q, %v, want approval left on", argument, said, err)
		}
	}
	held, ticket := ticketed(t)
	if err := held.Change(memoryconfig.WriteApproval, true); err != nil {
		t.Fatal(err)
	}
	ticket(func(ctx context.Context) {
		said, err := command.Run(ctx, &slash.Call{Platform: "tui", Config: held, Argument: "approval off"})
		if err == nil || !strings.Contains(err.Error(), "does not carry the grant "+server.CanLower) {
			t.Errorf("/memory approval off through a ticket without CanLower = %q, %v, want it refused", said, err)
		}
		if said, err := command.Run(ctx, &slash.Call{Platform: "tui", Config: held, Argument: "approval on"}); err != nil {
			t.Errorf("/memory approval on through a ticket without CanLower = %q, %v, want it run", said, err)
		}
	})
	if !memoryconfig.Approval(held) {
		t.Error("/memory approval off through a ticket without CanLower turned approval off")
	}
	if said, err := command.Run(ctx, &slash.Call{Platform: "tui", Config: cfg, Argument: "approval off"}); err != nil ||
		memoryconfig.Approval(cfg) {
		t.Errorf("/memory approval off at an icebath window = %q, %v, approval %v, want it off", said, err, memoryconfig.Approval(cfg))
	}
}
