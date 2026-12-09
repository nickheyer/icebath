package terminal

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	chatconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/googlechat/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
)

// Google Chat as the terminal host reads it: no backends of its own, and its own variable of the project, which no command of a profile
// gets
type registrant struct{}

func Register(registry *terminal.Registry) {
	registry.Register(registrant{})
}

func (registrant) Backends() []terminal.Backend { return nil }

// The variable of Google Chat's own that Project reads before Google Cloud's. The setting is not Private, as programs of the user's own
// read Google Cloud's project too, so the app keeps its own variable from every command here, as upstream keeps it
func (registrant) Withholds(*config.Config) []string {
	return []string{chatconfig.ProjectEnv}
}
