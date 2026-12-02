package config

import "github.com/nickheyer/icebath/v2/internal/config"

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Global: true,
		Title:  "On battery",
		About:  "Background work held while the computer runs on battery",
		Group:  config.GroupApp,
		Order:  66,
		Settings: []config.Setting{
			{Key: Waits, Title: "Work that waits", About: "Kinds of background work that wait for the computer to be plugged in.",
				Help: "Work you start yourself never waits, such as a model you download or an update you ask for.", Zero: "Nothing waits",
				Default: []string{Downloads, Indexing, Upkeep}, Options: func() []config.Option { return Kinds }},
			{Key: Above, Title: "Runs anyway above", About: "A charge above which waiting work runs on battery anyway.",
				Help: "Such as 80%: below it the work waits for the wall, above it the work runs.", Default: 0.0, Zero: "Never",
				Counts: config.Share, Least: config.Num(0), Most: config.Num(1)},
			{Key: Saver, Title: "Wait in power saving", About: "Waiting work waits while the system saves power, plugged in or not.",
				Help: "As the battery saver of Windows, Low Power Mode of a Mac or the low-power profile of Linux do.", Default: true},
		},
	}})
}
