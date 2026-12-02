package config

import gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"

// Name of the app, which its sessions record as their source
const Name = "weixin"

// Settings each profile has for the WeChat account it is linked to
const (
	Key = gatewayconfig.Key + "." + Name
	// What an account linked elsewhere is known by: its id and its token. Without them the account is linked by a code scanned with
	// the phone, and what that gives is kept in the profile's folder
	AccountID = Key + ".account_id"
	Token     = Key + ".token"
	// Addresses of the iLink service and of the one files are kept at
	BaseURL = Key + ".base_url"
	CDNURL  = Key + ".cdn_base_url"
	// How replies go out: each line as a message of its own, the wait between the messages of a reply, how many more times a message
	// that failed is tried, and the wait before the first of those tries
	SplitLines = Key + ".split_multiline_messages"
	PartGap    = Key + ".send_chunk_delay"
	Retries    = Key + ".send_chunk_retries"
	RetryGap   = Key + ".send_chunk_retry_delay"
	// How many refusals for sending too much, within how long, pause all sending, and for how long
	LimitCount  = Key + ".rate_limit_circuit_threshold"
	LimitWindow = Key + ".rate_limit_circuit_window"
	LimitPause  = Key + ".rate_limit_circuit_open"
)

// Addresses of the iLink service and of the one files are kept at
const (
	DefaultBaseURL = "https://ilinkai.weixin.qq.com"
	DefaultCDNURL  = "https://novac2c.cdn.weixin.qq.com/c2c"
)
