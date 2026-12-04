package security

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
	"github.com/nickheyer/icebath/v2/internal/security"
)

type checks struct {
	models *models.Models
}

// The models the profile uses on a tier whose provider may train on what is sent
func Register(host *security.Security, m *models.Models) {
	host.Register(checks{models: m})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "models.training", Title: "Models that train on what you send", Online: true, Run: c.training}}
}

// Every model a setting of the profile picks that a guard says is on a data-training tier, whether or not a person had the guards stop
// asking about it: what is sent to it, prompts, files and answers alike, may end up in the provider's future models. The guards may ask
// a provider its prices, so the check reaches out
func (c checks) training(ctx context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	for _, picked := range c.models.Picked(cfg) {
		for _, w := range c.models.Warned(ctx, cfg, models.Pick{Route: picked.Route}) {
			if w.Kind != models.Training {
				continue
			}
			finding := security.Finding{Key: picked.Key + ":" + picked.Route.Model, Severity: security.Medium,
				Title: picked.Route.Model + ", picked as " + picked.Where + ", may train on what you send",
				About: "What is sent to it, your prompts, the files the agent reads and the answers, may be used to train the provider's " +
					"future models, where others could come to see it. " + w.Text,
				Fix: "Pick the same model on a tier that does not train in " + picked.Where + " in /settings, or set Data-training tiers to " +
					"Never use them under Model guards in /settings."}
			if cfg.GetString(modelsconfig.GuardTraining) != modelsconfig.TrainingRefuse {
				finding.Repairs = "Sets Data-training tiers to Never use them, so such a model is refused wherever it is picked."
				finding.Repair = func(context.Context) (string, error) {
					if err := cfg.Set(modelsconfig.GuardTraining, modelsconfig.TrainingRefuse); err != nil {
						return "", err
					}
					return "Data-training tiers is set to Never use them, so such a model is refused wherever it is picked.", nil
				}
			}
			out = append(out, finding)
		}
	}
	return out, nil
}
