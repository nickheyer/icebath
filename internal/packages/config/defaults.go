package config

import "github.com/lotekrelay/icebath/v2/internal/config"

// Register adds package manager settings.
func Register(cfg *config.Config) {
	cfg.Register(config.Sections{
		{
			Key:   Key,
			Title: "Programs",
			About: "Downloads and PATH links",
			Group: config.GroupApp,
			Order: 50,
			Settings: []config.Setting{
				{Key: LazyInstalls, Title: "Download when needed", About: "Offer to download missing programs after your approval.",
					Default: true, Env: []string{"ICEBATH_LAZY_INSTALLS"}},
				{Key: ReleaseAge, Title: "Minimum release age", About: "Hold back Node package versions published fewer days ago.",
					Help: "Updates of feature Node packages wait until a version is this old. Zero turns the hold off.", Default: 14, Counts: "days",
					Least: config.Num(0), Advanced: true},
				{Key: ReleaseExempt, Title: "Release age exceptions", About: "Exact Node package versions the release age does not hold back.",
					Help:    "Write each as name@version, such as left-pad@1.3.0. An exception is removed once no Node project holds that version.",
					Default: []string{}, Empty: true, Entry: &config.Entry{Noun: "package"}, Advanced: true},
			},
		},
		{
			Key:    PathKey,
			Global: true,
			Title:  "On your PATH",
			About:  "Make installed commands available to other programs",
			Into:   Key,
			Settings: []config.Setting{
				{Key: LinkPrograms, Title: "Link commands", About: "Add installed commands to PATH.",
					Help: "Links commands into the icebath bin folder so other programs can find them. Container images always enable this.", Default: false},
				{Key: StoreFirst, Title: "Managed programs first", About: "Find managed programs before other copies on this computer.",
					Help:    "Commands icebath runs use its pinned programs even when another copy comes earlier on PATH. Off, your own copies win.",
					Default: false},
			},
		},
		{
			Key:    DownloadsKey,
			Global: true,
			Title:  "Download sources",
			About:  "Where shared program downloads come from",
			Into:   Key,
			Settings: []config.Setting{
				{Key: Mirrors, Title: "Artifact mirrors", About: "Mirrors tried in order when a download's own source fails.",
					Help: "Each mirror serves a file at mirror/sha256 of its pinned digest. Every download is checked against that digest, whichever " +
						"source serves it.", Default: []string{}, Empty: true, Entry: &config.Entry{Noun: "mirror"}, Advanced: true},
			},
		},
	})
}
