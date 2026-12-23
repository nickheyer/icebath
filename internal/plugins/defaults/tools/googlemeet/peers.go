package googlemeet

import (
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/peers"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// needs exposes peer routes and blocks peer removal while calls are still tracked for summaries.
type needs struct {
	calls *meet.Meet
}

func registerPeers(registry *peers.Registry, calls *meet.Meet) {
	registry.Register(needs{calls: calls})
}

func (needs) Routes() map[string]string {
	return map[string]string{meet.JoinRoute: "join Google Meet calls"}
}

func (n needs) Needs(cfg *config.Config, peer string) []string {
	count := 0
	for _, followed := range n.calls.Following(cfg) {
		name, _, _ := strings.Cut(followed.Peer, "/")
		if name == peer {
			count++
		}
	}
	if count == 0 {
		return nil
	}
	return []string{"pending summary for " + strs.Count(count, "active Google Meet call")}
}
