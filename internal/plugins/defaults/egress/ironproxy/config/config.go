package config

import (
	"net/netip"
	"slices"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/web"
)

const (
	Key = "proxy"
	// Enabled routes sandbox traffic through the proxy.
	Enabled = Key + ".enabled"
	// Enforce blocks Docker sandbox startup when the proxy is not ready.
	Enforce = Key + ".enforce_on_docker"
	// Source specifies the credential source for injected keys: env or bitwarden.
	Source = Key + ".credential_source"
	// Fallback lets startup fall back to environment variables when a key is missing from Bitwarden.
	Fallback    = Key + ".allow_env_fallback"
	AutoInstall = Key + ".auto_install"
	TunnelPort  = Key + ".tunnel_port"
	ExtraHosts  = Key + ".extra_allowed_hosts"
	// DenyCIDRs lists network ranges the proxy blocks. An empty list allows all networks.
	DenyCIDRs = Key + ".upstream_deny_cidrs"
)

// DefaultDeny lists the local, private, and embedded IPv4-in-IPv6 network ranges the proxy blocks by default, built on first use.
var DefaultDeny = sync.OnceValue(func() []string {
	all := slices.Concat(
		web.Unroutable(),
		web.Embedded(netip.MustParsePrefix("::/96")),
		web.Embedded(netip.MustParsePrefix("::ffff:0:0/96")),
		web.Embedded(netip.MustParsePrefix("::ffff:0:0:0/96")),
		web.Embedded(netip.MustParsePrefix("64:ff9b::/96")),
		web.Embedded(netip.MustParsePrefix("64:ff9b:1::/96")),
		web.Embedded(netip.MustParsePrefix("2002::/16")),
	)
	out := make([]string, 0, len(all))
	for _, prefix := range all {
		out = append(out, prefix.String())
	}
	return out
})

// Credential sources supported by the proxy.
const (
	FromEnv       = "env"
	FromBitwarden = "bitwarden"
)

// DefaultTunnelPort is the default proxy tunnel port (plain HTTP uses port+1, management uses port+2).
const DefaultTunnelPort = 9090

// Proxy identifies the key proxy picker.
const Proxy = "proxy"

// Options lists key proxy settings besides Enabled.
var Options = []string{Enforce, Source, Fallback, AutoInstall, TunnelPort, ExtraHosts, DenyCIDRs}
