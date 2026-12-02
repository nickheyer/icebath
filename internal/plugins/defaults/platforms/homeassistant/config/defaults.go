package config

import (
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access Home Assistant has: nobody writes there, the changes come from the person's own home, which the token lets in
var Shape = access.Shape{Env: "HASS", Trusted: true}

func Register(cfg *config.Config) {
	entity := &config.Entry{Noun: "entity"}
	settings := []config.Setting{
		{Key: URL, Title: "Address", About: "The address of your Home Assistant.", Help: "Such as http://homeassistant.local:8123.",
			Default: "", Starts: []string{"http://", "https://"}, Env: []string{"HASS_URL"}},
		{Key: Token, Title: "Token", About: "A long-lived access token of your account in Home Assistant.",
			Help: "Make one at the bottom of the Security tab of your profile page in Home Assistant.", Default: "", Secret: true,
			Env: []string{"HASS_TOKEN"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "Home Assistant", gatewayconfig.Has{Tier: gatewayconfig.TierMinimal})...)
	settings = append(settings,
		config.Setting{Key: WatchDomains, Title: "Watched kinds", About: "The kinds of thing whose changes are told to the agent.",
			Help: "Such as climate, binary_sensor or alarm_control_panel, the part of an entity's id before the dot.", Default: []string{},
			Entry: &config.Entry{Noun: "kind"}, Env: []string{"HASS_WATCH_DOMAINS"}},
		config.Setting{Key: WatchEntities, Title: "Watched things", About: "The things whose changes are told to the agent.",
			Help: "Each is the id of an entity, such as sensor.front_door.", Default: []string{}, Entry: entity,
			Env: []string{"HASS_WATCH_ENTITIES"}},
		config.Setting{Key: IgnoreEntities, Title: "Ignored things",
			About: "The things whose changes are never told, whatever else is watched.", Default: []string{}, Entry: entity,
			Env: []string{"HASS_IGNORE_ENTITIES"}},
		config.Setting{Key: WatchAll, Title: "Watch everything", About: "Tell the agent of every change in your home.",
			Help: "A home changes all the time, so this costs many replies. Prefer naming what to watch.", Default: false,
			Env: []string{"HASS_WATCH_ALL"}},
		config.Setting{Key: Cooldown, Title: "Cooldown", About: "The shortest time between two messages about the same thing.",
			Default: 30 * time.Second, Zero: "None", Env: []string{"HASS_COOLDOWN_SECONDS"}},
		config.Setting{Key: NotifyService, Title: "Answer service", About: "The service of Home Assistant that answers are sent through.",
			Help: "Such as notify.mobile_app_my_phone to have answers arrive on your phone. Left as it is, answers are kept as notifications " +
				"in Home Assistant.", Default: DefaultNotify, Env: []string{"HASS_NOTIFY_SERVICE"}, Advanced: true},
		config.Setting{Key: AllowEntities, Title: "Allowed things", About: "The only things the agent may see and act on with its tools.",
			Help: "Each is the id of an entity or a pattern with a star, such as light.* or sensor.porch*.", Default: []string{},
			Zero: "Everything", Entry: &config.Entry{Noun: "pattern"}, Env: []string{"HASS_ENTITY_ALLOWLIST"}},
		config.Setting{Key: DenyEntities, Title: "Hidden things", About: "Things the agent may neither see nor act on with its tools.",
			Help: "Each is the id of an entity or a pattern with a star, such as lock.* or camera.*.", Default: []string{},
			Entry: &config.Entry{Noun: "pattern"}, Env: []string{"HASS_ENTITY_DENYLIST"}},
		config.Setting{Key: MaxEntities, Title: "Most listed", About: "The most things one listing gives the agent.",
			Help: "A large home has thousands of things. The agent is told when a listing was cut short.", Default: 0, Zero: "No limit",
			Counts: "things", Least: config.Num(0), Env: []string{"HASS_MAX_ENTITIES"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Home Assistant",
		About:    "The changes of the things in your home",
		Order:    220,
		Settings: slices.Concat(settings, access.Settings(Key, Shape)),
	}})
}
