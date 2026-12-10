package config

const (
	Key = "network"
	// ForceIPv4 prefers IPv4 addresses when dialing hosts, avoiding broken IPv6 routes.
	ForceIPv4 = Key + ".force_ipv4"
	// ForceIPv4Variable overrides ForceIPv4 from the environment.
	ForceIPv4Variable = "ICEBATH_FORCE_IPV4"
)
