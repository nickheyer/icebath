package server

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	checkpointsconfig "github.com/lotekrelay/icebath/v2/internal/checkpoints/config"
	launchconfig "github.com/lotekrelay/icebath/v2/internal/launch/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// skillsKey stores the session's preloaded skills inside its model_config JSON.
const skillsKey = "_skills"

// storedSkills returns the skills persisted in session's model_config.
func storedSkills(session *sessionsv1.Session) []string {
	var recorded struct {
		Skills []string `json:"_skills"`
	}
	if session.GetModelConfig() == "" || json.Unmarshal([]byte(session.GetModelConfig()), &recorded) != nil {
		return nil
	}
	return recorded.Skills
}

// skillNames splits comma-separated and repeated skill entries into deduplicated names in order.
func skillNames(given []string) []string {
	var names []string
	for _, item := range given {
		for _, name := range strings.Split(item, ",") {
			if name = strings.TrimSpace(name); name != "" && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	return names
}

// launched applies a client's session overrides and persisted skills.
func (a *Agent) launched(ctx context.Context, id string, overrides *agentv1.Overrides) error {
	if overrides == nil {
		return nil
	}
	r, err := a.run(id)
	if err != nil {
		return err
	}
	store, err := a.store()
	if err != nil {
		return err
	}
	values := map[string]any{}
	if overrides.MaxTurns != nil {
		values[agentconfig.MaxTurns] = max(int(overrides.GetMaxTurns()), 0)
	}
	if overrides.RunBudget != nil {
		values[agentconfig.RunBudget] = max(overrides.GetRunBudget(), 0)
	}
	if overrides.PassSessionId != nil {
		values[agentconfig.PassSessionID] = overrides.GetPassSessionId()
	}
	if overrides.IgnoreRules != nil {
		values[agentconfig.IgnoreRules] = overrides.GetIgnoreRules()
	}
	if overrides.Checkpoints != nil {
		values[checkpointsconfig.Enabled] = overrides.GetCheckpoints()
	}
	var bare *bool
	if overrides.IgnoreUserConfig != nil {
		bare = new(overrides.GetIgnoreUserConfig())
	}
	if overrides.SafeMode != nil {
		values[launchconfig.SafeMode] = overrides.GetSafeMode()
		if overrides.GetSafeMode() {
			values[agentconfig.IgnoreRules] = true
			bare = new(true)
		}
	}
	skills := skillNames(overrides.GetSkills())
	if len(values) == 0 && bare == nil && len(skills) == 0 {
		return nil
	}
	merged, err := store.Configure(ctx, id, values, bare, false)
	if err != nil {
		return err
	}
	if len(skills) > 0 {
		if err := store.Update(ctx, id, sessions.Change{ModelConfig: map[string]any{skillsKey: skills}}); err != nil {
			return err
		}
	}
	r.mu.Lock()
	r.overrides = merged
	if len(skills) > 0 {
		r.skills = skills
	}
	r.mu.Unlock()
	a.changed(r)
	return nil
}
