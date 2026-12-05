package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// What a schedule or an update may take, each as a user picks it
func takes() func() []config.Option {
	return config.Options(
		config.Option{Value: Off, Title: "Off"},
		config.Option{Value: Snapshot, Title: "Snapshot", About: "Settings, sessions and keys saved in the settings folder"},
		config.Option{Value: Full, Title: "Full archive", About: "Full backup saved in the archive folder"},
	)
}

// Registers the settings of backups, left listing what of each profile an archive may leave out
func Register(cfg *config.Config, left func(values *config.Config) []config.Option) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Title:  "Backups",
		About:  "Settings, sessions and files",
		Group:  config.GroupApp,
		Order:  45,
		Global: true,
		Settings: []config.Setting{
			{Key: Folder, Title: "Folder", About: "Folder for saving and finding archives.",
				Help: "Snapshots stay with the settings.", Default: "backups",
				Path: &config.Path{Kind: config.PathFolder, InSettings: true}},
			{Key: Secrets, Title: "Keys and passwords", About: "Include saved keys and passwords in archives.",
				Help: "Turn this off before creating an archive to share. Restoring an archive without credentials keeps the local ones. Snapshots and pre-update backups always include credentials.", Default: true},
			{Key: Skip, Title: "Excluded files", About: "Files to exclude from archives.",
				Help: "These exclusions don't apply to settings, sessions or keys. Use Keys and passwords to exclude credentials.", Default: []string{}, Empty: true, OptionsOf: left},
			{Key: Keep, Title: "Manual retention", About: "Manual archives to keep. The oldest are deleted first.", Default: 10,
				Counts: "archives", Empty: true, Least: config.Num(1)},
			{Key: Schedule, Title: "Scheduled backup", About: "Backup type for scheduled runs.", Default: Snapshot,
				Options: takes()},
			{Key: Every, Title: "Interval", About: "Time between scheduled backups.", Default: 24 * time.Hour, Unit: time.Hour,
				Min: config.Bound(10 * time.Minute)},
			{Key: ScheduleKeep, Title: "Scheduled retention", About: "Scheduled archives to keep.", Default: 7,
				Counts: "archives", Least: config.Num(1)},
			{Key: BeforeUpdate, Title: "Update backup", About: "Backup type to create before updates.",
				Help: "Snapshots are quick and small. Full archives take longer and include all files.", Default: Snapshot,
				Options: takes()},
			{Key: UpdateKeep, Title: "Update retention", About: "Pre-update archives to keep.", Default: 5,
				Counts: "archives", Least: config.Num(1)},
			{Key: Snapshots, Title: "Snapshot retention", About: "Snapshots to keep. The oldest are deleted first.",
				Help: "No snapshots are deleted if the latest is missing a database.", Default: 20, Counts: "snapshots", Least: config.Num(1)},
			{Key: Largest, Title: "Snapshot file limit", About: "Exclude larger files from snapshots.", Default: 1 << 30,
				Counts: config.Bytes, Empty: true, Least: config.Num(1), Advanced: true},
			{Key: Mend, Title: "Automatic repair", About: "Restore damaged databases from the newest usable snapshot.",
				Help: "Runs after updates and during diagnostic repairs.", Default: true},
			{Key: Trusted, Title: "Trusted keys", About: "Signing keys trusted for restore without confirmation.",
				Help:    "Restoring an archive signed with an untrusted key requires confirmation.",
				Default: []string{}, Empty: true, Advanced: true},
		},
	}})
}
