package setup

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/setup"
	"github.com/nickheyer/icebath/v2/pkg/firstrun"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type steps struct {
	auxiliary *auxiliary.Auxiliary
}

// Registers the step of the helper models: which model each side job runs on, the model of new sessions until one is picked
func Register(host *setup.Setup, ax *auxiliary.Auxiliary) {
	host.Register(steps{auxiliary: ax})
}

func (s steps) Steps(*config.Config) []setup.Step {
	return []setup.Step{{Step: firstrun.Step{ID: "helpers", Title: "Helper models", Order: 30, Area: auxiliaryconfig.Key,
		About: "Models for side jobs such as reading images, naming sessions and summarizing long sessions. Each job uses the main " +
			"model until you pick a model for it."}, Look: s.look}}
}

// look reports which of the profile's helper tasks run on their own model. The rest use the main model for new sessions, which does not
// need any setup.
func (s steps) look(_ context.Context, cfg *config.Config) firstrun.Found {
	var own []string
	for _, task := range s.auxiliary.Of(cfg) {
		named := strings.TrimSpace(cfg.GetString(task.Key(auxiliaryconfig.Provider)))
		if named != "" && !strings.EqualFold(named, auxiliaryconfig.Auto) || task.Provider != "" {
			own = append(own, task.Title)
		}
	}
	if len(own) == 0 {
		return firstrun.Found{Done: true, Said: "Every helper task runs on the model of new sessions."}
	}
	return firstrun.Found{Done: true, Said: strs.Capital(strs.And(own)) + " have their own models. The rest use the main " +
		"model."}
}
