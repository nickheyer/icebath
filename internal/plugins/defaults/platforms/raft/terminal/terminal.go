package terminal

import (
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	raftconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/raft/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
)

// Raft as the terminal host reads it: no backends of its own, the profile the agent's commands run the raft program as
type registrant struct{}

func Register(registry *terminal.Registry) {
	registry.Register(registrant{})
}

func (registrant) Backends() []terminal.Backend { return nil }

// The Raft profile for the commands of a profile that has Raft turned on, and none for one that has not
func (registrant) Supplies(cfg *config.Config) map[string]string {
	profile := strings.TrimSpace(cfg.GetString(raftconfig.Profile))
	if !cfg.GetBool(gatewayconfig.Enabled(raftconfig.Name)) {
		profile = ""
	}
	return map[string]string{"RAFT_PROFILE": profile}
}
