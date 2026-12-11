package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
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
		Settings: []config.Setting{
			{Key: Enabled, Title: "Enabled", About: "Allow applications to access your providers through icebath.", Default: false,
				Help: "Create a key for each application on the Relay page. Provider terms govern whether subscriptions can be used by other applications."},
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
