package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Global: true,
		Title:  "Updates",
		About:  "Checks, channels and server restarts",
		Group:  config.GroupApp,
		Order:  62,
		Settings: []config.Setting{
			{Key: Check, Title: "Check for updates", About: "Check for updates in the background and notify when one is available.",
				Help: "Checks GitHub releases without installing. Use /update to install.", Default: false},
			{Key: CheckEvery, Title: "Check interval", About: "Time between update checks.",
				Help: "Failed checks retry within an hour.", Default: 24 * time.Hour, Min: config.Bound(time.Hour),
				Advanced: true},
			{Key: Restart, Title: "Restart servers", About: "Restart managed servers after updating.",
				Help: "Service managers restart them on the new version. A server started by hand finishes its work and stops, and the " +
					"update asks you to start it again.", Default: true},
			{Key: Programs, Title: "Refresh programs", About: "Update installed programs to the versions required by the new release.",
				Help:    "Runs on first startup of the new version.",
				Default: false, Advanced: true},
			{Key: Drain, Title: "Wait for work", About: "How long other windows and servers get to finish active work before an update stops them.",
				Help: "Windows close only when the new data format is incompatible. Servers started by hand also stop, so they do not keep " +
					"running the old version.", Default: 2 * time.Minute, Min: config.Bound(10 * time.Second), Max: config.Bound(time.Hour),
				Advanced: true},
			{Key: RestartWarning, Title: "Restart wait warning", About: "Time a restart waits for work in progress before it logs what it waits for.",
				Help: "A restart waits until replies, runs and background work finish, serving normally meanwhile. Send /restart now to stop " +
					"that work and restart at once.", Default: 30 * time.Minute, Min: config.Bound(time.Minute), Advanced: true},
			{Key: LocalChanges, Title: "Uncommitted changes", About: "How source updates handle uncommitted changes.",
				Default: Stash, Options: config.Options(
					config.Option{Value: Stash, Title: "Stash", About: "Stash before updating and restore afterward"},
					config.Option{Value: Discard, Title: "Discard"},
				), Advanced: true},
			{Key: OtherBranch, Title: "Another branch", About: "How source updates handle a different checked-out branch.",
				Default: Switch, Options: config.Options(
					config.Option{Value: Switch, Title: "Switch", About: "Switch to the channel branch and preserve yours"},
					config.Option{Value: InPlace, Title: "Merge", About: "Merge channel commits into your branch"},
					config.Option{Value: Leave, Title: "Skip", About: "Skip the update and explain why"},
				), Advanced: true},
			{Key: Repository, Title: "Repository", About: "GitHub repository used for icebath releases.",
				Help:    "Leave blank to use the installer record or the default repository.",
				Default: "", Empty: true, Env: []string{"ICEBATH_REPO_URL"}, Starts: []string{"https://", "http://"}, Advanced: true},
			{Key: Archive, Title: "Channel archive", About: "URL where custom release channels are published.",
				Help: "Each channel is a JSON file in this location named after the channel.", Default: DefaultArchive,
				Starts: []string{"https://", "http://"}, Advanced: true},
			{Key: Installs, Title: "Installs", About: "Update channel configured for each icebath installation.", Default: map[string]any{},
				Internal: true, Entry: &config.Entry{Noun: "install", Fields: []config.Setting{
					{Key: InstallPath, Title: "Folder", About: "Installation folder.", Default: ""},
					{Key: InstallChannel, Title: "Channel", About: "Configured update channel.", Default: ""},
				}}},
		},
	}})
}
