package setup

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	auxiliaryconfig "github.com/lotekrelay/icebath/v2/internal/auxiliary/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/setup"
	"github.com/lotekrelay/icebath/v2/pkg/firstrun"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type steps struct {
	auxiliary *auxiliary.Auxiliary
}

// Register adds the helper models setup step.
func Register(host *setup.Setup, ax *auxiliary.Auxiliary) {
	host.Register(steps{auxiliary: ax})
}

func (s steps) Steps(*config.Config) []setup.Step {
	return []setup.Step{{Step: firstrun.Step{ID: "helpers", Title: "Helper models", Order: 30, Area: auxiliaryconfig.Key,
		About: "Models for background tasks such as reading images, naming sessions, and summarizing long sessions. Each task uses the main " +
			"model until you pick a different model for it."}, Look: s.look}}
}

// look summarizes which helper tasks use custom models versus the main session model.
func (s steps) look(_ context.Context, cfg *config.Config, _ setup.Caller) firstrun.Found {
	var own []string
	for _, task := range s.auxiliary.Of(cfg) {
		named := strings.TrimSpace(cfg.GetString(task.Key(auxiliaryconfig.Provider)))
		if named != "" && !strings.EqualFold(named, auxiliaryconfig.Auto) || task.Provider != "" {
			own = append(own, task.Title)
		}
	}
	if len(own) == 0 {
		return firstrun.Found{Done: true, Said: "All helper tasks use the main model for new sessions."}
	}
	return firstrun.Found{Done: true, Said: strs.Capital(strs.And(own)) + " use custom models. Remaining tasks use the main model."}
}
