package config

import "github.com/nickheyer/icebath/v2/internal/config"

// Register defines the Sign-in proxy settings, listing the upstreams provider plugins offer through upstreams.
func Register(cfg *config.Config, upstreams func() []config.Option) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Sign-in proxy",
		About: "Let local apps use a provider sign-in",
		Group: config.GroupModels,
		Order: 85,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Enabled", About: "Forward requests from apps on this computer with your provider sign-in.",
				Help:    "Point an app at the address with /v1 and any key. Provider terms govern whether other apps may use your subscription.",
				Default: false, Slash: Name},
			{Key: Upstream, Title: "Upstream", About: "Provider sign-in added to each forwarded request.",
				Help: "Automatic picks the first upstream with a ready sign-in.", Default: Automatic, Slash: Name,
				Options: func() []config.Option {
					return append([]config.Option{{Value: Automatic, Title: "Automatic", About: "The first upstream with a ready sign-in"}},
						upstreams()...)
				}},
			{Key: Address, Title: "Address", About: "Local address and port for proxy requests.",
				Help:    "Addresses starting with 127 are reachable only from this computer. Non-loopback binds require the generated access key.",
				Default: DefaultAddress, Advanced: true},
		},
	}})
	cfg.Register(config.Credentials{Variables: []config.CredentialVariable{{Name: KeyVariable, Title: "Sign-in proxy"}}})
}
