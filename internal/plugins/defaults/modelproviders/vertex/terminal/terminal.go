package terminal

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	vertexconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/vertex/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
)

// registrant exposes Vertex credential file env vars that should be withheld from terminal commands.
type registrant struct{}

func Register(registry *terminal.Registry) {
	registry.Register(registrant{})
}

func (registrant) Backends() []terminal.Backend { return nil }

// Withholds returns Vertex and Google ADC key file env vars because no config setting declares them.
func (registrant) Withholds(*config.Config) []string {
	return []string{vertexconfig.CredentialsPathEnv, "GOOGLE_APPLICATION_CREDENTIALS"}
}
