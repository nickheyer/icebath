package uninstall

import (
	"context"
	"fmt"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/msgraph"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
)

type left struct {
	config *config.Config
	graph  *msgraph.Graph
}

// Register adds the Microsoft Graph registrant.
func Register(host *uninstall.Uninstall, cfg *config.Config, graph *msgraph.Graph) {
	host.Register(left{config: cfg, graph: graph})
}

// Leftovers returns remote Microsoft Graph subscriptions so uninstall can delete them before profile removal.
func (l left) Leftovers(context.Context, *config.Config) []uninstall.Leftover {
	names, err := profile.Names(l.config)
	if err != nil {
		return nil
	}
	var out []uninstall.Leftover
	for _, name := range names {
		cfg := l.config.In(name)
		for _, s := range l.graph.Kept(cfg, "") {
			out = append(out, uninstall.Leftover{Title: "Microsoft Graph subscription", Where: s.ID, Part: uninstall.Data, Profile: name,
				Remove: func(ctx context.Context) error {
					if err := l.graph.Remove(ctx, cfg, s.ID); err != nil {
						return fmt.Errorf("Failed to delete subscription on Microsoft Graph (it will remain active until expiration): %w", err)
					}
					return nil
				}})
		}
	}
	return out
}
