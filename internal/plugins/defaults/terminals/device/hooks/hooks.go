package hooks

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/device/bridge"
)

type points struct {
	bridge *bridge.Bridge
}

func Register(registry *hooks.Registry, b *bridge.Bridge) {
	registry.Register(points{bridge: b})
}

// Hooks lets closed and deleted sessions go of their devices and carries a device to the session a compacted history continues in.
func (p points) Hooks(cfg *config.Config) []hooks.Hook {
	profile := cfg.Profile()
	return []hooks.Hook{
		{Point: hooks.SessionFinalize, Name: "device[ended]", Owner: "device", Run: func(ctx context.Context, event hooks.Event) (*hooks.Result, error) {
			if finalized, ok := event.(hooks.Finalized); ok {
				p.bridge.Leave(ctx, profile, finalized.Session)
			}
			return nil, nil
		}},
		{Point: hooks.SessionDelete, Name: "device[deleted]", Owner: "device", Run: func(ctx context.Context, event hooks.Event) (*hooks.Result, error) {
			if deleted, ok := event.(hooks.Deleted); ok {
				p.bridge.Leave(ctx, profile, append([]string{deleted.Session}, deleted.IDs...)...)
			}
			return nil, nil
		}},
		{Point: hooks.PostCompaction, Name: "device[compacted]", Owner: "device", Run: func(_ context.Context, event hooks.Event) (*hooks.Result, error) {
			if compacted, ok := event.(hooks.Compacted); ok && compacted.Old != "" {
				p.bridge.Moved(profile, compacted.Old, compacted.Session)
			}
			return nil, nil
		}},
	}
}
