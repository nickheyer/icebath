package doctor

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// efforts flags entries in Reasoning by model that have an unrecognized effort level.
func efforts(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	table, _ := cfg.Get(agentconfig.ReasoningOverrides).(map[string]any)
	var out []doctor.Finding
	for _, model := range cfg.Order(agentconfig.ReasoningOverrides) {
		if _, ok := provider.ParseEffort(table[model]); ok {
			continue
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The reasoning effort set for " + model + " is not a known level, so " +
			"it uses the Reasoning effort setting", Key: model,
			Fix: "Set it to one of " + strs.Or(provider.Ladder) + " in Reasoning by model, in /settings agent, or remove the entry."})
	}
	return out, nil
}
