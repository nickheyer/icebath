package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Curator",
		About: "Tidies up the skills the agent wrote",
		Group: config.GroupAbilities,
		Order: 61,
		Settings: []config.Setting{
			{Key: Enabled, Title: "On", About: "Tidy the skills on its own while you are away.", Default: true, Slash: "curator"},
			{Key: Every, Title: "Interval", About: "Time between the runs of its own.", Default: 7 * 24 * time.Hour, Unit: time.Hour,
				Min: config.Bound(time.Hour), DefaultBelow: true, Slash: "curator"},
			{Key: Idle, Title: "Idle", About: "Time you must be away before a run of its own starts.", Default: 2 * time.Hour, Unit: time.Hour,
				Advanced: true},
			{Key: StaleAfter, Title: "Stale", About: "Days unused before a skill is marked stale.", Default: 14 * 24 * time.Hour,
				Unit: 24 * time.Hour, Min: config.Bound(24 * time.Hour), DefaultBelow: true, Advanced: true},
			{Key: ArchiveAfter, Title: "Archive", About: "Days unused before a skill is archived.", Default: 30 * 24 * time.Hour,
				Unit: 24 * time.Hour, Min: config.Bound(24 * time.Hour), DefaultBelow: true, Advanced: true},
			{Key: ArchiveTTL, Title: "Delete", About: "Days an archived skill is kept before it is deleted.", Default: time.Duration(0),
				Unit: 24 * time.Hour, Zero: "Never", Advanced: true},
			{Key: Consolidate, Title: "Merge", About: "Let a model merge skills that overlap.",
				Help: "Off, a run only marks and archives skills nobody used.", Default: false, Slash: "curator"},
			{Key: PruneBuiltins, Title: "Bundled", About: "Let the curator archive bundled skills nobody used.", Default: false, Advanced: true},
		},
	}, {
		Key:    BackupKey,
		Parent: Key,
		Title:  "Snapshots",
		About:  "Copies of the skills taken before a run changes them",
		Settings: []config.Setting{
			{Key: BackupEnabled, Title: "Back up first", About: "Save a snapshot of your skills before each run that changes them.",
				Help: "A snapshot shows what a run changed, and puts the skills or one skill back as they were.", Default: true},
			{Key: BackupKeep, Title: "How many", About: "How many skill snapshots to keep.", Default: 2, Counts: "snapshots",
				Least: config.Num(1)},
			{Key: BackupAge, Title: "Kept for", About: "How long a snapshot is kept, the newest one always.", Default: time.Duration(0),
				Unit: 24 * time.Hour, Zero: "Until replaced", Advanced: true},
		},
	}})
}
