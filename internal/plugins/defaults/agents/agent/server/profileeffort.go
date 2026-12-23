package server

import (
	"context"

	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
)

// SetProfileEffort sets the reasoning effort new sessions of the profile start with, or clears it, and lets session id follow the
// profile's effort from here on, as /reasoning <level> --global does.
func (a *Agent) SetProfileEffort(ctx context.Context, id, effort string, clear bool) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	var value any
	if !clear {
		if value, err = effortValue(effort); err != nil {
			return "", err
		}
	}
	if err := a.profileWrites(r); err != nil {
		return "", err
	}
	if err := a.config.In(r.profileName()).Set(agentconfig.ReasoningEffort, value); err != nil {
		return "", err
	}
	// The session drops an effort of its own, so the one just set for the profile is the one it uses.
	if err := a.keepOwn(ctx, r, map[string]any{agentconfig.ReasoningEffort: nil}); err != nil {
		return "", err
	}
	a.changed(r)
	now := a.shownEffort(r)
	if clear {
		return "Reasoning effort reset to " + now + " in this session and in new sessions for the profile.", nil
	}
	return "Reasoning effort is now " + now + " in this session and in new sessions for the profile.", nil
}
