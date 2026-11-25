package config

const (
	Key = "osv"
	// Where the malware check asks
	Endpoint = Key + ".endpoint"
	// How long an answer of the malware check is kept, a length of time
	CacheTTL = Key + ".cache_ttl"
)
