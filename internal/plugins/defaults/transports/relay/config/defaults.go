package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/relay/v1/relayv1connect"
)

func Register(cfg *config.Config) {
	// The relay's client list decides which applications may call it, so nothing but the relay writes or reads it.
	cfg.Register(config.Credentials{Files: []config.CredentialFile{{Path: Folder + "/" + ClientsName}}})
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Relay",
		About: "Share provider access with authorized applications",
		Group: config.GroupModels,
		Order: 80,
		Domain: &config.Domain{
			Domain:  "relay",
			Service: relayv1connect.RelayServiceName,
			RPCs:    []string{"Status", "AddClient", "RenewClient", "UpdateClient", "RemoveClient", "Models"},
			Label:   "Relay",
		},
		Settings: []config.Setting{
			{Key: Enabled, Title: "Enabled", About: "Allow applications to access your providers through icebath.", Default: false,
				Help:    "Create a key for each application with /relay add <name>. Provider terms govern whether subscriptions can be used by other applications.",
				Consent: "Enable relay? " + Notice},
			{Key: Providers, Title: "Available providers", About: "Providers available through the relay.", Default: []string{},
				Empty: true, Picks: providerconfig.PickProvider, Entry: &config.Entry{Noun: "provider"}},
			{Key: Address, Title: "Address", About: "Local address and port for relay requests.",
				Help: "Addresses starting with 127 are accessible only from this computer.", Default: DefaultAddress,
				Apply: config.Restart, Advanced: true},
			{Key: Remote, Title: "Remote access", About: "Allow the relay to listen on a network-accessible address.", Default: false,
				Help:  "Every request requires a key. Without TLS, keys are sent unencrypted. Enable only on a trusted network.",
				Apply: config.Restart, Advanced: true},
		},
	}})
}
