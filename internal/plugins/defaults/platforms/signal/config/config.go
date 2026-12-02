package config

import gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"

// Name of the app, which its sessions record as their source
const Name = "signal"

// Settings each profile has for its Signal account, which a signal-cli of the person's own keeps
const (
	Key = gatewayconfig.Key + "." + Name
	// Address signal-cli serves its HTTP API at
	HTTPURL = Key + ".http_url"
	// Phone number of the account signal-cli is signed in to
	Account = Key + ".account"
	// Stories people post are left unread
	IgnoreStories = Key + ".ignore_stories"
)

// Address signal-cli serves at when started as its documentation shows
const DefaultURL = "http://127.0.0.1:8080"
