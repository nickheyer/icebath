package config

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Desktop",
		About: "Virtual desktop for the agent",
		Group: config.GroupAbilities,
		Order: 50,
		Settings: []config.Setting{
			{Key: Placement, Title: "Location", About: "Where the agent desktop runs.", Default: Auto, Options: config.Options(
				config.Option{Value: Auto, Title: "Automatic", About: "Choose based on where commands run"},
				config.Option{Value: Terminal, Title: "Commands", About: "In the same sandbox as the agent's commands"},
				config.Option{Value: Gateway, Title: "Local", About: "On this computer, even when commands run in a sandbox"},
			)},
			{Key: AutoStart, Title: "Autostart", About: "Start the agent desktop when a tool needs a screen.",
				Help: "Requires Linux without an active display and the desktop dependencies installed.", Default: false},
			{Key: Geometry, Title: "Size", About: "Desktop screen resolution.", Help: "Use width x height.",
				Default: DefaultGeometry},
			{Key: IdleStop, Title: "Idle timeout", About: "Stop the desktop after this much inactivity.", Default: DefaultIdleStop * time.Minute,
				Unit: time.Minute, Empty: true, Min: config.Bound(0)},
			{Key: MinFreeMemory, Title: "Free memory", About: "Minimum free memory required to start the desktop.",
				Help: "Startup is blocked below this limit. Memory just above the limit triggers a warning.", Default: DefaultMinFreeMemory, Empty: true, Counts: "MB",
				Least: config.Num(1)},
		},
	}})
}
