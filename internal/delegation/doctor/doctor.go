package doctor

import (
	"context"
	"errors"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/delegation"
	delegationconfig "github.com/nickheyer/icebath/v2/internal/delegation/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
)

type checks struct {
	delegation *delegation.Delegation
}

// Registers the check of the way the subagents of delegate_task run
func Register(host *doctor.Doctor, dl *delegation.Delegation) {
	host.Register(checks{delegation: dl})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "delegation.backend", Title: "Subagents", Area: doctor.AreaTools, Order: 70, Run: c.backend}}
}

// Whether the way the settings pick for subagents can run here: one no plugin brings or that says it can't goes back to the built-in way
// on repair
func (c checks) backend(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	_, err := c.delegation.Active(cfg)
	var refusal *delegation.Refusal
	if !errors.As(err, &refusal) {
		return nil, err
	}
	finding := doctor.Finding{Status: doctor.Fail, Text: "Subagents can't start", Detail: refusal.Message, Key: "refused", Fix: refusal.Message}
	if delegation.Configured(cfg) != delegation.Default {
		finding.Repair = func(context.Context) (string, error) {
			return "Subagents run the built-in way", cfg.Set(delegationconfig.Backend, delegation.Default)
		}
	}
	return []doctor.Finding{finding}, nil
}
