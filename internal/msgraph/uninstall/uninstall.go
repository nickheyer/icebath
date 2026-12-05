package uninstall

import (
	"context"
	"fmt"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/msgraph"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
)

type left struct {
	config *config.Config
	graph  *msgraph.Graph
}

// Register adds the Microsoft Graph registrant.
func Register(host *uninstall.Uninstall, cfg *config.Config, graph *msgraph.Graph) {
	host.Register(left{config: cfg, graph: graph})
}

// Leftovers returns each profile's Microsoft Graph subscriptions, which Microsoft keeps outside the profile folders and which would post
// to an address that no longer answers until they expire. Each is deleted at Microsoft with its profile's data.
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
						return fmt.Errorf("Microsoft did not delete it, so it lasts until it expires: %w", err)
					}
					return nil
				}})
		}
	}
	return out
}
