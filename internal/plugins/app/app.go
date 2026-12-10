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

// Registries collects the terminal app registries and shared headless registries available to UI plugin facets.
type Registries struct {
	// Terminal app windows, dialogs, slash commands, keybindings, and UI settings.
	App *app.Registry
	// Provider sign-in flows for the providers screen.
	Connectors *providerapp.Registry
	// Custom renderers for tool calls.
	Views *toolsapp.Registry
	// Secret store entries and actions for the secret stores screen.
	SecretStores *secretsapp.Registry
	// Program setup rows displayed in the Programs view.
	Programs *packagesapp.Registry
	// Text-to-speech voices, speech recognizers, and wake-word engines for voice mode.
	Speech *speech.Registry
	// Shared values passed from headless facets to terminal app facets.
	Made *plugins.Made
}

// New constructs a terminal app registry bundle from the app hosts and populated headless registries.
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
