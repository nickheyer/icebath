package design

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/design/packs"
	"github.com/lotekrelay/icebath/v2/internal/security"
)

type checks struct {
	packs *packs.Packs
}

// registerSecurity registers checks for writable Impeccable engine binaries.
func registerSecurity(registry *security.Registry, p *packs.Packs) {
	registry.Register(checks{packs: p})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "design.engine", Title: "Impeccable engine", Run: c.engine}}
}

// engine checks whether the active Impeccable engine binary or its parent folder can be modified by other users.
func (c checks) engine(ctx context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !packs.On(cfg, packs.Impeccable) {
		return nil, nil
	}
	_, found, _, err := c.packs.Engine(ctx, cfg, false)
	if err != nil || found.Program == "" {
		return nil, nil
	}
	return security.Swappable(found.Program, "engine_", "the Impeccable engine")
}
