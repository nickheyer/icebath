package doctor

import (
	"context"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
)

// Whether the guard of the retries of a reply with nothing in it is as the settings mean it: a Retry cost limit not above zero gives way to
// the default; with the guard off a costly model's reply of nothing is paid for three times more, and the same nothing again and again
func silent(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !cfg.GetBool(agentconfig.EmptyGuard) {
		return []doctor.Finding{{Status: doctor.Note, Text: "A reply of nothing is asked again three times whatever each try costs", Key: "off",
			Fix: "Turn Guard silent retries on in /settings agent to ask a costly model once alone, and not again once it repeats itself."}}, nil
	}
	if cast.ToFloat64(cfg.Get(agentconfig.EmptyThreshold)) <= 0 {
		return []doctor.Finding{{Status: doctor.Warn, Text: "Retry cost limit is not above zero, so 0.25 dollars is used", Key: "threshold",
			Fix: "Set Retry cost limit above zero in /settings agent."}}, nil
	}
	return nil, nil
}
