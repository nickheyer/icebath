package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Registers the settings of the browser, the cloud services offered to the profile of the values as given
func Register(cfg *config.Config, services func(values *config.Config) []config.Option) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Browser",
		About: "The browser the agent uses to open web pages",
		Group: config.GroupAbilities,
		Order: 40,
		Settings: []config.Setting{
			{Key: CloudProvider, Title: "Location", About: "Where the agent's web pages open: on this computer or in a cloud browser.",
				Default: Local, Picks: PickPlace,
				OptionsOf: func(values *config.Config) []config.Option {
					return append([]config.Option{{Value: Local, Title: LocalTitle, About: "A browser on this computer"},
						{Value: Auto, Title: AutoTitle, About: "A cloud browser a key is held for, else this computer"}}, services(values)...)
				}},
			{Key: Engine, Title: "Engine", About: "Which engine the local browser runs on.", Default: Chromium, Options: config.Options(
				config.Option{Value: Chromium, Title: "Chromium", About: "The standard browser, which most sites expect"},
				config.Option{Value: Lightpanda, Title: "Lightpanda", About: "A lighter browser with no window, quick to start"},
			)},
			{Key: Headed, Title: "Window", About: "Show the browser window instead of running the browser hidden.", Default: false},
			{Key: UseRealProfile, Title: "Profile", About: "Let the agent use a copy of your own browser profile and sign-ins.", Default: false},
			{Key: RealProfileAutoclose, Title: "Autoclose", About: "Let the agent offer to close your browser when your profile is locked.",
				Help: "Closing the browser loses unsaved tabs. Only matters while Profile is on.", Default: false, Advanced: true},
			{Key: TabMarker, Title: "Marker", About: "Mark the tab that the agent uses so you can tell the tab apart.", Default: true,
				Env: []string{TabMarkerEnv}, Advanced: true},
			{Key: DialogPolicy, Title: "Pop-ups", About: "What happens when a page shows an alert, confirm or prompt pop-up.", Default: MustRespond,
				Options: config.Options(
					config.Option{Value: MustRespond, Title: "Agent", About: "The agent answers each pop-up"},
					config.Option{Value: AutoDismiss, Title: "Dismiss", About: "Close each pop-up without accepting it"},
					config.Option{Value: AutoAccept, Title: "Accept", About: "Accept every pop-up"},
				)},
			{Key: PrivateURLs, Title: "Private", About: "Let a browser off this computer open local and private network addresses.",
				Help: "A browser on this computer may always open them.", Default: false, Advanced: true},
			{Key: LocalForPrivate, Title: "Fallback", About: "Open private addresses in the local browser when pages open in a cloud browser.",
				Default: true, Advanced: true},
			{Key: RealProfilePin, Title: "Source", About: "Which profile of your own browser the agent copies.",
				Help: "A profile that is gone stops the copy. Empty uses the last one used.", Default: "", Empty: true, Picks: PickProfile,
				Advanced: true},
			{Key: UserDataDir, Title: "Folder", About: "The folder that keeps one browser profile for every session.",
				Help: "Empty makes a new one for each session.", Default: "", Empty: true, Path: &config.Path{Kind: config.PathFolder},
				Advanced: true},
			{Key: CDPURL, Title: "Address", About: "The address of a browser of yours that the agent uses instead of starting one.",
				Default: "", Env: []string{CDPURLEnv}, Custom: true},
			{Key: ExecutablePath, Title: "Program", About: "The browser program that runs instead of the bundled Chromium.", Default: "",
				Empty: true, Path: &config.Path{Kind: config.PathProgram, Exists: true}, Picks: PickProgram, Advanced: true},
			{Key: ChromiumArgs, Title: "Flags", About: "Command line flags added to every Chromium start.",
				Help: "One flag per item, or one per line.", Default: []string{}, Split: config.SplitLines, Advanced: true},
			{Key: CommandTimeout, Title: "Startup", About: "How long to wait for the browser to start and answer.", Default: 30 * time.Second,
				Min: config.Bound(5 * time.Second), Advanced: true},
			{Key: InactivityTimeout, Title: "Idle", About: "How long an unused browser session stays open.", Default: 2 * time.Minute,
				Min: config.Bound(30 * time.Second), Env: []string{InactivityTimeoutEnv}, Advanced: true},
			{Key: DialogTimeout, Title: "Wait", About: "How long a pop-up waits for an answer before it is dismissed.", Default: 5 * time.Minute,
				Min: config.Bound(time.Second), DefaultBelow: true, Advanced: true},
			{Key: ExecWorkspace, Title: "Workspace", About: "The folder where browser code keeps its files for every task.",
				Help: "Empty makes a new one for each task.", Default: "", Empty: true, Env: []string{ExecWorkspaceEnv},
				Path: &config.Path{Kind: config.PathFolder}, Advanced: true},
			{Key: SnapshotThreshold, Title: "Snapshot", About: "How much of a page snapshot a browser tool returns before the rest goes to a file.",
				Help: "The agent can page through that file.", Default: 15000, Counts: "characters", Least: config.Num(1000), Advanced: true},
			{Key: RestrictEvaluate, Title: "Restrict", About: "Refuse page scripts that read cookies, storage or form values or reach the network.",
				Default: false, Advanced: true},
			{Key: AllowUnsafeEvaluate, Title: "Unsafe", About: "Let page scripts reach cookies, storage and form values even while Restrict is on.",
				Default: false, Advanced: true},
		},
	}})
}
