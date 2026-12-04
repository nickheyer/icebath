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
		About:  "How icebath finds and installs new versions",
		Group:  config.GroupApp,
		Order:  62,
		Settings: []config.Setting{
			{Key: Check, Title: "Check for updates", About: "Check for updates in the background and notify when one is available.",
				Help: "Checks GitHub releases without installing. Use /update to install.", Default: false},
			{Key: CheckEvery, Title: "Check interval", About: "Time between update checks.",
				Help: "Failed checks retry within an hour.", Default: 24 * time.Hour, Min: config.Bound(time.Hour),
				Advanced: true},
			{Key: Restart, Title: "Restart servers", About: "Restart managed servers after updating.",
				Help: "systemd, launchd and the service manager of Windows start them again on the new version. A server started by hand is " +
					"told to start again.", Default: true},
			{Key: Programs, Title: "Refresh programs", About: "Update installed programs to the versions required by the new release.",
				Help:    "Done the first time the new version starts.",
				Default: false, Advanced: true},
			{Key: Drain, Title: "Wait for work", About: "How long other terminals get to finish a reply before an update closes them.",
				Help: "Other terminals and servers close only when the new storage format is incompatible with the old version.", Default: 2 * time.Minute, Min: config.Bound(10 * time.Second), Max: config.Bound(time.Hour),
				Advanced: true},
			{Key: LocalChanges, Title: "Uncommitted changes", About: "How source updates handle uncommitted changes.",
				Default: Stash, Options: config.Options(
					config.Option{Value: Stash, Title: "Set aside", About: "Stash before updating and restore afterward"},
					config.Option{Value: Discard, Title: "Discard"},
				), Advanced: true},
			{Key: OtherBranch, Title: "Another branch", About: "How source updates handle a different checked-out branch.",
				Default: Switch, Options: config.Options(
					config.Option{Value: Switch, Title: "Switch", About: "Switch to the channel's branch and preserve your branch"},
					config.Option{Value: InPlace, Title: "Update in place", About: "Merge the channel's commits into your branch"},
					config.Option{Value: Leave, Title: "Leave it", About: "Skip the update and explain why"},
				), Advanced: true},
			{Key: Repository, Title: "Repository", About: "The GitHub repository the releases of icebath come from.",
				Help:    "Empty uses the installer's record, or icebath's address.",
				Default: "", Empty: true, Env: []string{"ICEBATH_REPO_URL"}, Starts: []string{"https://", "http://"}, Advanced: true},
			{Key: Archive, Title: "Channel archive", About: "Where the channels other than stable and main are published.",
				Help: "Each channel is a JSON file in this folder, named for the channel.", Default: DefaultArchive,
				Starts: []string{"https://", "http://"}, Advanced: true},
			{Key: Installs, Title: "Installs", About: "The channel each install of icebath on this computer follows.", Default: map[string]any{},
				Internal: true, Entry: &config.Entry{Noun: "install", Fields: []config.Setting{
					{Key: InstallPath, Title: "Folder", About: "Installation folder.", Default: ""},
					{Key: InstallChannel, Title: "Channel", About: "The channel the install follows.", Default: ""},
				}}},
		},
	}})
}
