package config

const (
	Key = "network"
	// Every connection icebath opens tries the IPv4 addresses of a host first, for networks whose IPv6 route only times out
	ForceIPv4 = Key + ".force_ipv4"
	// Variable that sets it over the file
	ForceIPv4Variable = "ICEBATH_FORCE_IPV4"
)
