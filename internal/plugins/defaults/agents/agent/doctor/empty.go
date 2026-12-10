package doctor

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
)

// silent notes when the empty-reply retry guard is disabled.
func silent(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !cfg.GetBool(agentconfig.EmptyGuard) {
		return []doctor.Finding{{Status: doctor.Note, Text: "Empty replies retry three times regardless of per-attempt cost", Key: "off",
			Fix: "Enable Limit blank reply retries in /settings agent to cap costly retries at one and stop repeated identical empty replies."}}, nil
	}
	return nil, nil
}
