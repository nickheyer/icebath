package config

const (
	Key = "osv"
	// OSV query endpoint URL.
	Endpoint = Key + ".endpoint"
	// Cache duration for malware check results.
	CacheTTL = Key + ".cache_ttl"
)
