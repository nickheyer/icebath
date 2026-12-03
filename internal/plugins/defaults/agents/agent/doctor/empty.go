package doctor

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
)

// silent notes when Guard silent retries is off.
func silent(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !cfg.GetBool(agentconfig.EmptyGuard) {
		return []doctor.Finding{{Status: doctor.Note, Text: "A reply of nothing is asked again three times whatever each try costs", Key: "off",
			Fix: "Turn Guard silent retries on in /settings agent to ask a costly model once alone, and not again once it repeats itself."}}, nil
	}
	return nil, nil
}
