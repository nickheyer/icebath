package terminal

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	chatconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/googlechat/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
)

// Terminal facet for Google Chat; registers no backends and withholds the Chat-specific project env var.
type registrant struct{}

func Register(registry *terminal.Registry) {
	registry.Register(registrant{})
}

func (registrant) Backends() []terminal.Backend { return nil }

// Withholds GOOGLE_CHAT_PROJECT_ID from subprocesses while leaving GOOGLE_CLOUD_PROJECT visible.
func (registrant) Withholds(*config.Config) []string {
	return []string{chatconfig.ProjectEnv}
}
