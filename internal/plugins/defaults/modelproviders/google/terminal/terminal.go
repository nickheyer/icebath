package terminal

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	googleconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
)

// registrant exposes Vertex credential file env vars that should be withheld from terminal commands.
type registrant struct{}

func Register(registry *terminal.Registry) {
	registry.Register(registrant{})
}

func (registrant) Backends() []terminal.Backend { return nil }

// Withholds returns Vertex and Google ADC key file env vars because no config setting declares them.
func (registrant) Withholds(*config.Config) []string {
	return []string{googleconfig.CredentialsPathEnv, "GOOGLE_APPLICATION_CREDENTIALS"}
}
