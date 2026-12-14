package config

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

// DefaultDeny lists the local and private network ranges the proxy blocks by default.
var DefaultDeny = []string{"0.0.0.0/8", "127.0.0.0/8", "::/128", "::1/128", "169.254.0.0/16", "fe80::/10", "10.0.0.0/8", "172.16.0.0/12",
	"192.168.0.0/16", "fc00::/7", "::ffff:0:0/96", "64:ff9b::/96", "64:ff9b:1::/48", "100.64.0.0/10", "198.18.0.0/15", "240.0.0.0/4"}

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
