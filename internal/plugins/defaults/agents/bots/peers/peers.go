package peers

import (
	"context"
	"fmt"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/peers"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The bots as peers come and go: a peer is not removed while the bots of the profile have messages on their way to its bots or being
// answered there, as nothing could follow them any more; and a check of a peer says whether it tells of its bots and takes messages to
// them, by the routes of the bots its icebath lists
type needs struct {
	store *mail.Store
}

func Register(registry *peers.Registry, store *mail.Store) {
	registry.Register(needs{store: store})
}

func (needs) Routes() map[string]string {
	return map[string]string{"bots_list": "tell what bots it has", "bots_send": "take messages to its bots"}
}

func (n needs) Needs(cfg *config.Config, peer string) []string {
	pending, err := n.store.Pending(context.Background(), cfg.Profile(), peer)
	switch {
	case err != nil:
		return []string{fmt.Sprintf("the messages of the bots, which could not be read (%s)", strs.Line(err.Error()))}
	case pending > 0:
		return []string{strs.Count(pending, "message") + " of the bots on the way to it"}
	}
	return nil
}
