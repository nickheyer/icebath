package relay

import (
	"context"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	botsconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Commands is the runner registrant that restricts slash commands sent by local bots, peer bots, or room hosts
// to the profile's skill commands and configured teammate commands.
type Commands struct {
	registry *slash.Registry
}

// Commanding returns the registrant that limits bot commands to what registry offers as skill commands and the profile's teammate
// commands.
func Commanding(registry *slash.Registry) Commands {
	return Commands{registry: registry}
}

func (Commands) Sources() []runner.Source { return nil }

// Allows implements runner.Commander for bot authors (bot:), which are not fronted by a chat app. They can run skill
// commands and configured teammate commands under the bots relay platform, and cannot relax session protections (botGuard).
// Other authors are handled by the registrant fronting their chat.
func (c Commands) Allows(_ context.Context, cfg *config.Config, _ string, author tools.Author) (runner.Allowance, bool) {
	if !strings.HasPrefix(author.ID, "bot:") {
		return runner.Allowance{}, false
	}
	return runner.Allowance{Platform: Source, Commands: c.allowed(cfg), Guarded: botGuard}, true
}

// botGuard explains why another bot cannot relax protections in a target profile regardless of allowed teammate commands.
const botGuard = "Another bot cannot lower the protections of this profile. Send the command yourself from your icebath client."

// allowed returns the deduplicated list of commands a bot may run under cfg, always non-nil so empty config permits only skill commands.
func (c Commands) allowed(cfg *config.Config) []string {
	names := []string{}
	for _, name := range cfg.GetStringSlice(botsconfig.Commands) {
		if name = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(name), "/")); name != "" {
			names = append(names, name)
		}
	}
	for _, command := range c.registry.Commands(cfg) {
		if command.Skill {
			names = append(names, strings.ToLower(command.Name))
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}
