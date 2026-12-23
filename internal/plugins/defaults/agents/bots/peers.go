package bots

import (
	"context"
	"fmt"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/peers"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// needs guards against removing peers with in-flight bot messages and advertises required peer bot routes.
type needs struct {
	store *mail.Store
}

func registerPeers(registry *peers.Registry, store *mail.Store) {
	registry.Register(needs{store: store})
}

func (needs) Routes() map[string]string {
	return map[string]string{"bots_list": "list remote bots", "bots_send": "deliver messages to remote bots"}
}

func (n needs) Needs(cfg *config.Config, peer string) []string {
	pending, err := n.store.Pending(context.Background(), cfg.Profile(), peer)
	switch {
	case err != nil:
		return []string{fmt.Sprintf("bot messages could not be read (%s)", strs.Line(err.Error()))}
	case pending > 0:
		return []string{strs.Count(pending, "bot message") + " in flight to this peer"}
	}
	return nil
}
