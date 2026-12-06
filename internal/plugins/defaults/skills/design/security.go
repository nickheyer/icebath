package design

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/packs"
	"github.com/nickheyer/icebath/v2/internal/security"
)

type checks struct {
	packs *packs.Packs
}

// Whether others can swap the programs the design packs run as the user: Impeccable's engine, which its checks run on every write
func registerSecurity(registry *security.Registry, p *packs.Packs) {
	registry.Register(checks{packs: p})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "design.engine", Title: "The engine of Impeccable", Run: c.engine}}
}

// Whether the engine of Impeccable found here, or the folder it lies in, may be changed by others, while Impeccable is on
func (c checks) engine(ctx context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !packs.On(cfg, packs.Impeccable) {
		return nil, nil
	}
	_, found, _, err := c.packs.Engine(ctx, cfg, false)
	if err != nil || found.Program == "" {
		return nil, nil
	}
	return security.Swappable(found.Program, "engine_", "the engine of Impeccable")
}
