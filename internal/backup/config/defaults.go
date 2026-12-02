package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// What a schedule or an update may take, each as a person picks it
func takes(none string) func() []config.Option {
	return config.Options(
		config.Option{Value: Off, Title: "Nothing", About: none},
		config.Option{Value: Snapshot, Title: "Snapshot", About: "Settings, sessions and keys, kept beside the settings"},
		config.Option{Value: Full, Title: "Full archive", About: "Everything an archive holds, saved in the folder of archives"},
	)
}

// Registers the settings of backups, left listing what of each profile an archive may leave out
func Register(cfg *config.Config, left func(values *config.Config) []config.Option) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Title:  "Backups",
		About:  "Copies of settings, sessions and files to restore",
		Group:  config.GroupApp,
		Order:  45,
		Global: true,
		Settings: []config.Setting{
			{Key: Folder, Title: "Folder", About: "Where archives are saved and looked for.",
				Help: "Such as a drive kept apart from this computer. Snapshots stay with the settings.", Default: "", Zero: "Default folder",
				Path: &config.Path{Kind: config.PathFolder}},
			{Key: Secrets, Title: "Keys and passwords", About: "Put the keys and passwords icebath keeps into archives.",
				Help: "Off, an archive can be handed on safely and a restore keeps the keys this computer has. Snapshots and backups " +
					"before an update always hold them.", Default: true},
			{Key: Skip, Title: "Left out", About: "What archives leave out, such as logs or file checkpoints.",
				Help: "Settings, sessions and keys are always kept.", Default: []string{}, Zero: "Nothing", OptionsOf: left},
			{Key: Keep, Title: "Kept by hand", About: "How many archives made by hand are kept, the oldest removed first.", Default: 10,
				Counts: "archives", Zero: "All of them", Least: config.Num(0)},
			{Key: Schedule, Title: "On a schedule", About: "What icebath takes by itself every so often.", Default: Snapshot,
				Options: takes("Nothing is taken without you")},
			{Key: Every, Title: "Every", About: "How often the schedule takes one.", Default: 24 * time.Hour, Unit: time.Hour,
				Min: config.Bound(10 * time.Minute)},
			{Key: ScheduleKeep, Title: "Kept from the schedule", About: "How many archives the schedule made are kept.", Default: 7,
				Counts: "archives", Least: config.Num(1)},
			{Key: BeforeUpdate, Title: "Before an update", About: "What is taken before icebath updates itself.",
				Help: "A snapshot is quick and small. A full archive takes longer and holds everything.", Default: Snapshot,
				Options: takes("An update goes on with no copy taken")},
			{Key: UpdateKeep, Title: "Kept from updates", About: "How many archives taken before updates are kept.", Default: 5,
				Counts: "archives", Least: config.Num(1)},
			{Key: Snapshots, Title: "Snapshots kept", About: "How many snapshots are kept, the oldest removed first.",
				Help: "None is removed while the newest one missed a database.", Default: 20, Counts: "snapshots", Least: config.Num(1)},
			{Key: Largest, Title: "Largest snapshot file", About: "Files bigger than this are left out of snapshots.", Default: 1 << 30,
				Counts: config.Bytes, Zero: "No limit", Least: config.Num(0), Advanced: true},
			{Key: Mend, Title: "Repair from snapshots", About: "Restore a damaged database from the newest snapshot that holds a good copy.",
				Help: "Done after an update and when the doctor repairs what it found.", Default: true},
			{Key: Trusted, Title: "Trusted keys", About: "Keys of other installations whose archives restore as this one's own.",
				Help:    "Each archive names the key it was signed with. An archive of another key asks before it restores.",
				Default: []string{}, Zero: "None", Advanced: true},
		},
	}})
}
