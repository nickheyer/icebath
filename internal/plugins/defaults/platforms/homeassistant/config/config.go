package config

import gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"

// Platform identifier recorded as the session source.
const Name = "homeassistant"

// Profile settings for Home Assistant.
const (
	Key = gatewayconfig.Key + "." + Name
	// Home Assistant server URL and long-lived access token.
	URL   = Key + ".url"
	Token = Key + ".token"
	// Entity filters controlling which state changes trigger messages.
	WatchDomains   = Key + ".watch_domains"
	WatchEntities  = Key + ".watch_entities"
	IgnoreEntities = Key + ".ignore_entities"
	WatchAll       = Key + ".watch_all"
	// Minimum interval between messages for the same entity.
	Cooldown = Key + ".cooldown"
	// Home Assistant service used to send replies.
	NotifyService = Key + ".notify_service"
	// Tool entity allowlist, denylist, and maximum list response count.
	AllowEntities = Key + ".entity_allowlist"
	DenyEntities  = Key + ".entity_denylist"
	MaxEntities   = Key + ".max_entities"
)

// Default Home Assistant server URL.
const DefaultURL = "http://homeassistant.local:8123"

// Synthetic chat ID for Home Assistant state change events.
const Events = "ha_events"

// Default notification service.
const DefaultNotify = "persistent_notification.create"
