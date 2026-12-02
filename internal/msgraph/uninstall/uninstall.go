package uninstall

import (
	"context"
	"errors"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/msgraph"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type left struct {
	config *config.Config
	graph  *msgraph.Graph
}

// What Microsoft Graph leaves outside the folders of the profiles: the subscriptions at Microsoft, which would post to an address no
// longer answered until they end, deleted there with the data of their profile
func Register(host *uninstall.Uninstall, cfg *config.Config, graph *msgraph.Graph) {
	host.Register(left{config: cfg, graph: graph})
}

func (l left) Leftovers(context.Context, *config.Config) []uninstall.Leftover {
	names, err := profile.Names(l.config)
	if err != nil {
		return nil
	}
	var out []uninstall.Leftover
	for _, name := range names {
		cfg := l.config.In(name)
		for _, s := range l.graph.Kept(cfg, "") {
			out = append(out, uninstall.Leftover{Title: "Subscription of Microsoft Graph for " + strs.Filled(s.Title, s.Owner),
				Where: s.ID + ", " + s.Resource, Part: uninstall.Data, Profile: name, Remove: func(ctx context.Context) error {
					if err := l.graph.Remove(ctx, cfg, s.ID); err != nil {
						return errors.New("The subscription " + s.ID + " was not let go of, and Microsoft may keep it until it ends: " +
							err.Error())
					}
					return nil
				}})
		}
	}
	return out
}
