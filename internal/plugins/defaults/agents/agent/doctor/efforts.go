package doctor

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Every entry of Reasoning by model whose effort is none of the ladder nor an entry of a provider's own tier: such an entry is passed over,
// so its model thinks as Reasoning effort says rather than as the entry meant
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
