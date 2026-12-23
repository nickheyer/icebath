package config

import gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"

// Name is the platform identifier recorded on Weixin sessions.
const Name = "weixin"

// Configuration keys for a profile's linked WeChat account.
const (
	Key = gatewayconfig.Key + "." + Name
	// Credentials for an externally linked account; if omitted, QR login saves them in the profile directory.
	AccountID = Key + ".account_id"
	Token     = Key + ".token"
	// iLink API and CDN file base URLs.
	BaseURL = Key + ".base_url"
	CDNURL  = Key + ".cdn_base_url"
	// Outbound chunking, spacing, and retry settings.
	SplitLines = Key + ".split_multiline_messages"
	PartGap    = Key + ".send_chunk_delay"
	Retries    = Key + ".send_chunk_retries"
	RetryGap   = Key + ".send_chunk_retry_delay"
	// Rate-limit circuit breaker threshold, window, and cooldown duration.
	LimitCount  = Key + ".rate_limit_circuit_threshold"
	LimitWindow = Key + ".rate_limit_circuit_window"
	LimitPause  = Key + ".rate_limit_circuit_open"
)

// Default iLink service and CDN base URLs.
const (
	DefaultBaseURL = "https://ilinkai.weixin.qq.com"
	DefaultCDNURL  = "https://novac2c.cdn.weixin.qq.com/c2c"
)
