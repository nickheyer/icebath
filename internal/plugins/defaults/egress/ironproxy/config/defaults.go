package config

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Key proxy",
		About: "Keeps your API keys out of Docker sandboxes",
		Into:  terminalconfig.Key,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Key proxy", About: "Route sandbox traffic through a proxy that injects your API keys.",
				Help: "Keeps real keys outside Docker sandboxes. Enabling sets up the proxy first.", Default: false, Picks: Proxy},
			{Key: Enforce, Title: "Required", About: "Block Docker sandbox startup until the proxy is ready.",
				Help: "Disable to allow startup without the proxy, with a warning.", Default: true},
			{Key: Source, Title: "Source", About: "Source of the API keys injected by the proxy.", Default: FromEnv,
				Options: config.Options(
					config.Option{Value: FromEnv, Title: "Environment", About: "Local environment variables"},
					config.Option{Value: FromBitwarden, Title: "Bitwarden", About: "Bitwarden Secrets Manager"},
				)},
			{Key: Fallback, Title: "Fallback", About: "Fall back to environment keys when Bitwarden is disabled or missing a key.",
				Help: "Applies only when Source is Bitwarden.", Default: false},
			{Key: AutoInstall, Title: "Autoinstall", About: "Download the proxy program when it is missing.", Default: true},
			{Key: TunnelPort, Title: "Port", About: "Local proxy port.",
				Help: "Plain HTTP uses the next port. Changes apply when the proxy is set up again.", Default: DefaultTunnelPort, Counts: config.Plain,
				Least: config.Num(1), Most: config.Num(65534), Advanced: true},
			{Key: ExtraHosts, Title: "Sites", About: "Additional hosts sandboxes can access through the proxy.",
				Help: "Changes apply when the proxy is set up again.", Default: []string{}, Entry: &config.Entry{Noun: "site"}, Advanced: true},
			{Key: DenyCIDRs, Title: "Blocked networks", About: "Network ranges blocked by the proxy.",
				Default: slices.Clone(DefaultDeny), Help: "Changes apply when the proxy is set up again.",
				Entry: &config.Entry{Noun: "network range"}, Advanced: true},
		},
	}})
}
