package slash

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/server"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

type commands struct {
	hooks *server.Service
	// told is this feature's own status, which a bare /webhooks answers with.
	told status.Registrant
}

// Register adds /webhooks to registry. hooks runs its verbs, and told answers a bare call.
func Register(registry *slash.Registry, hooks *server.Service, told status.Registrant) {
	registry.Register(commands{hooks: hooks, told: told})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "webhooks", UiAction: slash.OpenView("webhooks"), Usage: server.VerbsUsage, Sessionless: true,
		ReadOnly: true, Help: "List, add, change, test, sign, rotate, renew and remove the webhooks that run the agent when a service posts " +
			"an event, and read the events they received",
		Run: c.run}}
}

// run answers a bare /webhooks with the feature's status and opens the client's webhooks view, and runs a verb otherwise. A caller whose
// chat app restricts its commands may only read, and a chat user sees a new secret masked.
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	cfg, rest := call.Config, strings.TrimSpace(call.Argument)
	if named, after := profile.Split(call.Argument); named != "" {
		reached, err := views.Profile(ctx, cfg, named)
		if err != nil {
			return "", err
		}
		cfg, rest = reached, strings.TrimSpace(after)
	}
	if rest == "" {
		call.Open(slash.OpenView("webhooks"))
		return views.Told("This profile has no webhook. Add one with /webhooks add <name>.", c.told)(ctx, cfg, call, rest)
	}
	return c.hooks.Verbs(ctx, cfg, rest, call.Commands != nil, tools.AuthorOf(ctx).ID == "")
}
