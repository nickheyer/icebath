package googlemeet

import (
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/peers"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The bot as peers come and go: a peer is not removed while a call the profile asked of it is followed for its summary, which nothing could
// fetch any more. And a check of a peer says whether it sits in calls, by the route its icebath lists
type needs struct {
	calls *meet.Meet
}

func registerPeers(registry *peers.Registry, calls *meet.Meet) {
	registry.Register(needs{calls: calls})
}

func (needs) Routes() map[string]string {
	return map[string]string{meet.JoinRoute: "sit in Google Meet calls for you"}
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
	return []string{"the summary of " + strs.Count(count, "Google Meet call") + " it sits in"}
}
