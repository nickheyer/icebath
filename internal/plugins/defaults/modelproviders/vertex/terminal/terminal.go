package terminal

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	vertexconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/vertex/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
)

// Vertex as the terminal host reads it: no backends of its own, and the variables naming the file of a service account's key, which no
// command of a profile gets
type registrant struct{}

func Register(registry *terminal.Registry) {
	registry.Register(registrant{})
}

func (registrant) Backends() []terminal.Backend { return nil }

// The variables the sign-in reads the file of a service account's key from: Vertex's own, then the one of Google's Application Default
// Credentials. No setting declares them, so the provider keeps them from every command itself
func (registrant) Withholds(*config.Config) []string {
	return []string{vertexconfig.CredentialsPathEnv, "GOOGLE_APPLICATION_CREDENTIALS"}
}
