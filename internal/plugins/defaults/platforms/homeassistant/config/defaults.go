package config

import (
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access Home Assistant has: nobody writes there, the changes come from the user's own home, which the token lets in
var Shape = access.Shape{Env: "HASS", Trusted: true}

func Register(cfg *config.Config) {
	entity := &config.Entry{Noun: "entity"}
	settings := []config.Setting{
		{Key: URL, Title: "Address", About: "Home Assistant URL.", Default: DefaultURL, Starts: []string{"http://", "https://"},
			Env: []string{"HASS_URL"}, Private: true},
		{Key: Token, Title: "Token", About: "Long-lived Home Assistant access token.",
			Help: "Create one under Security in your Home Assistant profile.", Default: "", Secret: true,
			Env: []string{"HASS_TOKEN"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "Home Assistant", gatewayconfig.Has{Tier: gatewayconfig.TierMinimal})...)
	settings = append(settings,
		config.Setting{Key: WatchDomains, Title: "Watched domains", About: "Entity domains to monitor for changes.",
			Help: "A domain is the part of an entity ID before the dot.", Default: []string{},
			Entry: &config.Entry{Noun: "domain"}, Env: []string{"HASS_WATCH_DOMAINS"}},
		config.Setting{Key: WatchEntities, Title: "Watched entities", About: "Entity IDs to monitor for changes.",
			Help: "Enter entity IDs.", Default: []string{}, Entry: entity,
			Env: []string{"HASS_WATCH_ENTITIES"}},
		config.Setting{Key: IgnoreEntities, Title: "Ignored entities",
			About: "Entities to exclude from monitoring, regardless of other settings.", Default: []string{}, Entry: entity,
			Env: []string{"HASS_IGNORE_ENTITIES"}},
		config.Setting{Key: WatchAll, Title: "Watch everything", About: "Send all entity changes to the agent.",
			Help: "Frequent state changes can trigger many replies. Select specific entities to limit activity.", Default: false,
			Env: []string{"HASS_WATCH_ALL"}},
		config.Setting{Key: Cooldown, Title: "Cooldown", About: "Minimum time between notifications for the same entity.",
			Default: 30 * time.Second, Env: []string{"HASS_COOLDOWN_SECONDS"}},
		config.Setting{Key: NotifyService, Title: "Notification service", About: "Home Assistant service for delivering replies.",
			Help: "Use a mobile app's notify service to send replies to that phone.", Default: DefaultNotify,
			Env: []string{"HASS_NOTIFY_SERVICE"}, Advanced: true},
		config.Setting{Key: AllowEntities, Title: "Allowed entities", About: "Entities the agent can view and control.",
			Help: "Enter entity IDs or patterns with * wildcards.", Default: []string{"*"},
			Entry: &config.Entry{Noun: "pattern"}, Env: []string{"HASS_ENTITY_ALLOWLIST"}},
		config.Setting{Key: DenyEntities, Title: "Hidden entities", About: "Entities the agent cannot view or control.",
			Help: "Enter entity IDs or patterns with * wildcards.", Default: []string{},
			Entry: &config.Entry{Noun: "pattern"}, Env: []string{"HASS_ENTITY_DENYLIST"}},
		config.Setting{Key: MaxEntities, Title: "List limit", About: "Maximum entities returned in one listing.",
			Help: "Limits large responses. The agent sees a note when results are truncated.", Default: 0, Empty: true,
			Counts: "entities", Least: config.Num(1), Env: []string{"HASS_MAX_ENTITIES"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Home Assistant",
		About:    "Monitor and control Home Assistant entities",
		Order:    220,
		Settings: gatewayconfig.Private(slices.Concat(settings, access.Settings(Key, Shape))),
	}})
}
