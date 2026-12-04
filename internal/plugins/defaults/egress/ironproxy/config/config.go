package config

const (
	Key = "proxy"
	// Sandbox traffic goes through the proxy
	Enabled = Key + ".enabled"
	// A Docker sandbox refuses to start while the proxy is not ready, and its settings may not undo the proxy
	Enforce = Key + ".enforce_on_docker"
	// Where the proxy gets the real keys it puts in: env or bitwarden
	Source = Key + ".credential_source"
	// With the key source Bitwarden, keys missing there come from this machine's environment instead of the start failing
	Fallback    = Key + ".allow_env_fallback"
	AutoInstall = Key + ".auto_install"
	TunnelPort  = Key + ".tunnel_port"
	ExtraHosts  = Key + ".extra_allowed_hosts"
	// Networks the proxy refuses to connect to. A saved empty list refuses none.
	DenyCIDRs = Key + ".upstream_deny_cidrs"
)

// DefaultDeny lists the local and private network ranges the proxy blocks by default.
var DefaultDeny = []string{"127.0.0.0/8", "::1/128", "169.254.0.0/16", "fe80::/10", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7",
	"::ffff:0:0/96", "100.64.0.0/10", "198.18.0.0/15"}

// Key sources of the proxy
const (
	FromEnv       = "env"
	FromBitwarden = "bitwarden"
)

// Port of the tunnel unless the settings name another. The plain http one is after it, the management one after that
const DefaultTunnelPort = 9090

// Kind of the picker of the key proxy: its page, which sets the proxy up as hiding the keys turns on
const Proxy = "proxy"

// Settings of the key proxy besides its switch, which its page changes and its row on Sandbox covers
var Options = []string{Enforce, Source, Fallback, AutoInstall, TunnelPort, ExtraHosts, DenyCIDRs}
