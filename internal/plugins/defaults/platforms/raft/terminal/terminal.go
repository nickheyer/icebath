package terminal

import (
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	raftconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/raft/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
)

// registrant supplies RAFT_PROFILE to child command environments.
type registrant struct{}

func Register(registry *terminal.Registry) {
	registry.Register(registrant{})
}

func (registrant) Backends() []terminal.Backend { return nil }

// Supplies returns RAFT_PROFILE when Raft is enabled, or empty when disabled.
func (registrant) Supplies(cfg *config.Config) map[string]string {
	profile := strings.TrimSpace(cfg.GetString(raftconfig.Profile))
	if !cfg.GetBool(gatewayconfig.Enabled(raftconfig.Name)) {
		profile = ""
	}
	return map[string]string{"RAFT_PROFILE": profile}
}
