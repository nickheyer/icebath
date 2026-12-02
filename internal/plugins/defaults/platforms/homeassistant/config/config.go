package config

import gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"

// Name of the app, which its sessions record as their source
const Name = "homeassistant"

// Settings each profile has for the person's Home Assistant
const (
	Key = gatewayconfig.Key + "." + Name
	// Address of Home Assistant, and a long-lived access token of the person's account there
	URL   = Key + ".url"
	Token = Key + ".token"
	// Things whose changes arrive as messages: every entity of the domains, the entities named, or every entity there is; never those ignored
	WatchDomains   = Key + ".watch_domains"
	WatchEntities  = Key + ".watch_entities"
	IgnoreEntities = Key + ".ignore_entities"
	WatchAll       = Key + ".watch_all"
	// Shortest time between two messages about the same entity
	Cooldown = Key + ".cooldown"
	// Service answers are sent through, a notification kept in Home Assistant unless another is named
	NotifyService = Key + ".notify_service"
	// What the agent's tools may see and act on: only the things that match a pattern of the first list when it holds any, never those
	// that match one of the second, and how many things one listing gives at most, as many as there are when zero
	AllowEntities = Key + ".entity_allowlist"
	DenyEntities  = Key + ".entity_denylist"
	MaxEntities   = Key + ".max_entities"
)

// Where Home Assistant is while the profile names no address
const DefaultURL = "http://homeassistant.local:8123"

// The one chat every change arrives in
const Events = "ha_events"

// Service that keeps a notification in Home Assistant until it is dismissed
const DefaultNotify = "persistent_notification.create"
