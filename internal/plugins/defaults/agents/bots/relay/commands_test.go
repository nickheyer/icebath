package relay

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	botsconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// offered is a slash registrant offering a fixed set of commands.
type offered []slash.Command

// Commands returns the commands, each with a Run that answers nothing, since the registry leaves out a command with no Run of its own.
func (o offered) Commands(*config.Config) []slash.Command {
	out := slices.Clone([]slash.Command(o))
	for i := range out {
		if out[i].Run == nil {
			out[i].Run = func(context.Context, *slash.Call) (string, error) { return "", nil }
		}
	}
	return out
}

// Verify that a command another icebath bot sends may run only the profile's skill commands until the profile lists teammate
// commands, that it is judged as coming from the bots relay, and that chat senders and the local user are left to whoever fronts their
// chat.
func TestBotCommandsRunOnlySkillsAndTeammateCommands(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	botsconfig.Register(cfg)
	t.Cleanup(func() { cfg.Close() })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	settings := cfg.In("default")
	registry := new(slash.Registry)
	registry.Register(offered{{Name: "setup"}, {Name: "skill-a", Skill: true}, {Name: "cron"}})
	limits := Commanding(registry)
	ctx := t.Context()
	for _, bot := range []string{tools.BotID("profile-a", ""), tools.BotID("profile-b", "host-b"), tools.BotID("room-a", "host-c")} {
		allowed, fronts := limits.Allows(ctx, settings, "session-a", tools.Author{ID: bot, Name: "Bot", Bot: true})
		if !fronts || allowed.Platform != Source || !slices.Equal(allowed.Commands, []string{"skill-a"}) {
			t.Fatalf("Allows(%s) = %+v, %v; want only skill-a from the bots relay", bot, allowed, fronts)
		}
		if allowed.Guarded == "" {
			t.Fatalf("Allows(%s) leaves a bot free to lower a protection, want it guarded", bot)
		}
	}
	if err := settings.Set(botsconfig.Commands, []string{"/Cron", " status "}); err != nil {
		t.Fatal(err)
	}
	allowed, fronts := limits.Allows(ctx, settings, "session-a", tools.Author{ID: tools.BotID("profile-a", ""), Bot: true})
	if !fronts || !slices.Equal(allowed.Commands, []string{"cron", "skill-a", "status"}) {
		t.Fatalf("Allows with teammate commands = %+v, %v; want cron, skill-a and status", allowed, fronts)
	}
	for _, author := range []tools.Author{{ID: "user-a", Name: "User A"}, {}} {
		if allowed, fronts := limits.Allows(ctx, settings, "session-a", author); fronts {
			t.Errorf("Allows(%+v) = %+v, want no answer for a sender who is no icebath bot", author, allowed)
		}
	}
}
