package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Curator",
		About: "Maintain agent-created skills",
		Group: config.GroupAbilities,
		Order: 61,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Enabled", About: "Automatically maintain skills while you are inactive.", Default: true, Slash: "curator"},
			{Key: Every, Title: "Interval", About: "Time between automatic runs.", Default: 7 * 24 * time.Hour, Unit: time.Hour,
				Min: config.Bound(time.Hour), DefaultBelow: true, Slash: "curator"},
			{Key: Idle, Title: "Idle delay", About: "Required inactivity before an automatic run.", Default: 2 * time.Hour, Unit: time.Hour,
				Advanced: true},
			{Key: StaleAfter, Title: "Stale threshold", About: "How long a skill can go unused before the curator marks it stale.", Default: 14 * 24 * time.Hour,
				Unit: 24 * time.Hour, Min: config.Bound(24 * time.Hour), DefaultBelow: true, Advanced: true},
			{Key: ArchiveAfter, Title: "Archive threshold", About: "How long a skill can go unused before the curator archives it.", Default: 30 * 24 * time.Hour,
				Unit: 24 * time.Hour, Min: config.Bound(24 * time.Hour), DefaultBelow: true, Advanced: true},
			{Key: ArchiveTTL, Title: "Archive retention", About: "How long to keep archived skills before deletion.", Default: time.Duration(0),
				Unit: 24 * time.Hour, Empty: true, Advanced: true},
			{Key: Consolidate, Title: "Merge", About: "Use a model to merge overlapping skills.",
				Help: "Disable to only mark stale skills and archive unused skills.", Default: false, Slash: "curator"},
			{Key: PruneBuiltins, Title: "Include bundled", About: "Allow archiving unused bundled skills.", Default: false, Advanced: true},
		},
	}, {
		Key:    BackupKey,
		Parent: Key,
		Title:  "Snapshots",
		About:  "Skill backups before changes",
		Settings: []config.Setting{
			{Key: BackupEnabled, Title: "Enabled", About: "Back up skills before each run that changes them.",
				Help: "Compare changes or restore individual skills or the full snapshot.", Default: true},
			{Key: BackupKeep, Title: "Retention limit", About: "Maximum skill snapshots to retain.", Default: 2, Counts: "snapshots",
				Least: config.Num(1)},
			{Key: BackupAge, Title: "Retention", About: "How long to keep snapshots. The newest is always retained.", Default: time.Duration(0),
				Unit: 24 * time.Hour, Empty: true, Advanced: true},
		},
	}})
}
