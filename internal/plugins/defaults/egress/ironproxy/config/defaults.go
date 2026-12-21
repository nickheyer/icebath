package config

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/egress/v1/egressv1connect"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Key proxy",
		About: "Keeps your API keys out of Docker sandboxes",
		Into:  terminalconfig.Key,
		Domain: &config.Domain{
			Domain:  "egress",
			Service: egressv1connect.EgressServiceName,
			RPCs:    []string{"Status", "Turn", "Start", "Stop", "Reload", "Text"},
			Label:   "Key proxy",
		},
		Settings: []config.Setting{
			{Key: Enabled, Title: "Hide keys", About: "Route sandbox traffic through a proxy that injects your API keys.",
				Help: "Keeps real keys outside Docker sandboxes. Enabling sets up the proxy first.", Default: false, Picks: Proxy},
			{Key: Enforce, Title: "Required", About: "Block Docker sandbox startup until the proxy is ready.",
				Help: "Disable to allow startup without the proxy, with a warning.", Default: true},
			{Key: Source, Title: "Source", About: "Where the proxy gets API keys to inject.", Default: FromEnv,
				Options: config.Options(
					config.Option{Value: FromEnv, Title: "Environment", About: "Local environment variables"},
					config.Option{Value: FromBitwarden, Title: "Bitwarden", About: "Bitwarden Secrets Manager"},
				)},
			{Key: Fallback, Title: "Fallback", About: "Fall back to environment keys when Bitwarden is off or missing a key.",
				Help: "Applies only when Source is Bitwarden.", Default: false},
			{Key: AutoInstall, Title: "Autoinstall", About: "Download the proxy program when it is missing.", Default: true},
			{Key: TunnelPort, Title: "Port", About: "Local proxy port.",
				Help: "Plain HTTP uses the next port and the management API the one after. Changes apply after re-running proxy setup.", Default: DefaultTunnelPort, Counts: config.Plain,
				Least: config.Num(1), Most: config.Num(65533), Advanced: true},
			{Key: ExtraHosts, Title: "Sites", About: "Additional hosts sandboxes can access through the proxy.",
				Help: "Changes apply after re-running proxy setup.", Default: []string{}, Entry: &config.Entry{Noun: "site"}, Advanced: true},
			{Key: DenyCIDRs, Title: "Blocked networks", About: "Network ranges blocked by the proxy.",
				Default: slices.Clone(DefaultDeny()), Help: "Changes apply after re-running proxy setup.",
				Entry: &config.Entry{Noun: "network range"}, Advanced: true},
		},
	}})
}
