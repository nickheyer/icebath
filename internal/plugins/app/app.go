package pluginsapp

import (
	"github.com/nickheyer/icebath/v2/internal/app"
	packagesapp "github.com/nickheyer/icebath/v2/internal/packages/app"
	"github.com/nickheyer/icebath/v2/internal/plugins"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
	secretsapp "github.com/nickheyer/icebath/v2/internal/secrets/app"
	"github.com/nickheyer/icebath/v2/internal/speech"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
)

// Registries is the set of registries a plugin's terminal app facet can add to, with the headless registries such a facet reads
type Registries struct {
	// Screens for the terminal app: windows, dialogs, slash commands, keys and the settings they follow
	App *app.Registry
	// Ways to sign in provider accounts from the providers screen
	Connectors *providerapp.Registry
	// Views for tool calls that read badly as plain arguments and text
	Views *toolsapp.Registry
	// Rows for the secret stores screen, with the actions each store offers there
	SecretStores *secretsapp.Registry
	// Rows that features add to their program pages in Programs, for example the place where each program is set up
	Programs *packagesapp.Registry
	// Voices, recognizers and wake word engines. The host gives the pipelines behind voice mode
	Speech *speech.Registry
	// Values that a plugin's headless facets made for its terminal app facet, for example the flags a launch gave
	Made *plugins.Made
}

// New returns the registries for terminal app facets over the hosts a terminal app built and the headless registries already filled
func New(
	headless *plugins.Registries,
	a *app.App,
	cn *providerapp.Connectors,
	tv *toolsapp.Views,
	ss *secretsapp.Stores,
	pg *packagesapp.Programs,
) *Registries {
	return &Registries{
		App:          &a.Registry,
		Connectors:   &cn.Registry,
		Views:        &tv.Registry,
		SecretStores: &ss.Registry,
		Programs:     &pg.Registry,
		Speech:       headless.Speech,
		Made:         headless.Made,
	}
}
