package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/install"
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
			{Key: Check, Title: "Look for new versions", About: "Look for a newer icebath in the background and say when one is out.",
				Help: "Looking reads the releases of icebath on GitHub and changes nothing. /update installs what it found.", Default: true},
			{Key: CheckEvery, Title: "Look again after", About: "How long icebath waits before it looks for a newer version again.",
				Help: "A look that failed is tried again within the hour.", Default: 24 * time.Hour, Min: config.Bound(time.Hour),
				Advanced: true},
			{Key: Restart, Title: "Restart servers", About: "Restart the servers a service manager runs once the new version is in place.",
				Help: "systemd, launchd and the service manager of Windows start them again on the new version. A server started by hand is " +
					"told to start again.", Default: true},
			{Key: Programs, Title: "Refresh programs", About: "Bring the programs features installed to the versions a new icebath pins.",
				Help:    "Done the first time the new version starts, such as the helper of computer use or a Python set of voice mode.",
				Default: true, Advanced: true},
			{Key: Drain, Title: "Wait for work", About: "How long other windows get to finish a reply before an update closes them.",
				Help: "Only a new version that keeps things in a way the old one can't read closes the other windows and servers of this " +
					"icebath.", Default: 2 * time.Minute, Min: config.Bound(10 * time.Second), Max: config.Bound(time.Hour), Advanced: true},
			{Key: LocalChanges, Title: "Changes in a checkout", About: "What an update of a source checkout does with changes not committed there.",
				Default: Stash, Options: config.Options(
					config.Option{Value: Stash, Title: "Set aside", About: "Put aside before the update and put back after it"},
					config.Option{Value: Discard, Title: "Throw away", About: "Lose the changes not committed"},
				), Advanced: true},
			{Key: OtherBranch, Title: "Another branch", About: "What an update of a source checkout does when another branch is checked out.",
				Default: Switch, Options: config.Options(
					config.Option{Value: Switch, Title: "Switch", About: "Check out the branch of the channel, keeping yours as it is"},
					config.Option{Value: InPlace, Title: "Update in place", About: "Bring the commits of the channel into your branch"},
					config.Option{Value: Leave, Title: "Leave it", About: "Change nothing and say why"},
				), Advanced: true},
			{Key: Repository, Title: "Repository", About: "The GitHub repository the releases of icebath come from.",
				Help: "Such as https://github.com/you/icebath for a fork that publishes releases.", Default: install.Repository,
				Env: []string{"ICEBATH_REPO_URL"}, Starts: []string{"https://", "http://"}, Advanced: true},
			{Key: Archive, Title: "Channel archive", About: "Where the channels other than stable and main are published.",
				Help: "Each channel is a file of this folder, such as channels/canary.json.", Default: DefaultArchive,
				Starts: []string{"https://", "http://"}, Advanced: true},
			{Key: Installs, Title: "Installs", About: "The channel each install of icebath on this computer follows.", Default: map[string]any{},
				Internal: true, Entry: &config.Entry{Noun: "install", Fields: []config.Setting{
					{Key: InstallPath, Title: "Folder", About: "The folder of the program of the install.", Default: ""},
					{Key: InstallChannel, Title: "Channel", About: "The channel the install follows.", Default: ""},
				}}},
		},
	}})
}
