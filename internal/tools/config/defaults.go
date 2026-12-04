package config

import "github.com/nickheyer/icebath/v2/internal/config"

// Registers the settings of the tools: tools lists every tool, sets the toolsets and tools of a profile a toolset may be made of, and places
// the places whose sessions get tools, such as the terminal app and each chat app
func Register(cfg *config.Config, tools func() []config.Option, sets func(values *config.Config) []config.Option, places func() []config.Option) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Tools",
		About: "Enable tools and limit their output",
		Group: config.GroupAbilities,
		Order: 10,
		Settings: []config.Setting{
			{Key: Disabled, Title: "Disabled", About: "Tools that the agent cannot use.", Default: []string{}, Options: tools, Custom: true},
			{Key: Toolsets, Title: "Custom toolsets", About: "Named collections of tools and other toolsets.",
				Help:    "Toolsets can include other toolsets, but cannot include themselves.",
				Default: map[string]any{}, Empty: true, Apply: config.NextMessage, Entry: &config.Entry{Noun: "toolset", Fields: []config.Setting{
					{Key: SetAbout, Title: "Description", About: "What the toolset is for.", Default: ""},
					{Key: SetMembers, Title: "Contents", About: "Included tool and toolset names.", Default: []string{}, Need: true,
						NamesOf: sets},
				}}},
			{Key: Places, Title: "Places", About: "Toolsets available in each chat app, scheduled jobs and other environments.",
				Help:    "Each place starts from a toolset that suits it. Change one on the Tools screen, under Places.",
				Default: map[string]any{}, Empty: true, Apply: config.NextMessage, Custom: true,
				Entry: &config.Entry{Noun: "place", Names: places, Fields: []config.Setting{
					{Key: PlaceBase, Title: "Starts from", About: "Override the environment's default toolset.",
						Default: "", Empty: true, NamesOf: sets},
					{Key: PlaceOn, Title: "Turned on", About: "Additional tools and toolsets.", Default: []string{}, NamesOf: sets},
					{Key: PlaceOff, Title: "Turned off", About: "Excluded tools and toolsets.", Default: []string{}, NamesOf: sets},
				}}},
			{Key: Held, Title: "Restrict toolsets", About: "Restrict sessions to the listed toolsets.", Default: false,
				Internal: true},
			{Key: Only, Title: "Allowed toolsets", About: "Toolsets permitted for the session.", Default: []string{}, Internal: true},
			{Key: InlineDiffs, Title: "Diffs", About: "Show the changes to a file as a diff in the session.", Default: true},
			{Key: InlineImages, Title: "Images", About: "How images are drawn in the windows: sessions, files, screenshots and pets.",
				Help: "Automatic chooses the best supported image format. Doctor explains the selection.", Default: ImagesAuto,
				Options: config.Options(
					config.Option{Value: ImagesAuto, Title: "Automatic", About: "Best supported format"},
					config.Option{Value: ImagesKitty, Title: "Kitty", About: "Kitty graphics, in kitty, Ghostty, WezTerm and Konsole"},
					config.Option{Value: ImagesSixel, Title: "Sixel", About: "Sixel, in foot, xterm, WezTerm, Konsole and others"},
					config.Option{Value: ImagesITerm, Title: "iTerm2", About: "iTerm2 images, in iTerm2, WezTerm and mintty"},
					config.Option{Value: ImagesBlock, Title: "Blocks", About: "Colored text blocks supported by any terminal"},
					config.Option{Value: ImagesOff, Title: "Off", About: "Show file paths instead of images"})},
			{Key: EditApproval, Title: "Edit approval", About: "When the agent asks you before it changes a file.",
				Help: "Review and approve each edit individually. Editors configure this per session.", Default: EditsWorkspace,
				Options: config.Options(Edits()...)},
			{Key: RedactSecrets, Title: "Redact", About: "Hide API keys and tokens in everything tools show the agent.",
				Default: true, Env: []string{"ICEBATH_REDACT_SECRETS"}},
			{Key: TrustedWorkspaces, Title: "Trusted", About: "Folders where code checkers may run the project's own programs.",
				Help: "The git worktree you work in is always trusted.", Default: []string{}, Entry: &config.Entry{Noun: "folder"},
				Path: &config.Path{Kind: config.PathFolder}, Split: config.SplitLines},
			{Key: OutputMaxBytes, Title: "Output", About: "Maximum command output sent to the agent.",
				Help: "For longer output, keep the beginning and end.", Default: 50000, Counts: "characters", Advanced: true},
			{Key: OutputMaxLines, Title: "Lines", About: "Maximum lines per file read.", Default: 2000, Counts: "lines",
				Least: config.Num(1), Advanced: true},
			{Key: OutputMaxLineLength, Title: "Width", About: "Maximum characters per line when reading files.", Default: 2000,
				Counts: "characters", Least: config.Num(1), Advanced: true},
			{Key: BudgetMCPResult, Title: "MCP", About: "MCP result size that triggers saving to a file.", Default: 50000,
				Counts: "characters", Least: config.Num(1), Advanced: true},
		},
	}, {
		Key:    Search,
		Parent: Key,
		Title:  "Tool search",
		About:  "Find rarely used tools by search to save context",
		Order:  5,
		Settings: []config.Setting{
			{Key: SearchEnabled, Title: "When", About: "When to load tools through search instead of including the full catalog.",
				Help: "The agent searches for tools, reads their definitions and calls them as needed. Automatic enables search at the context threshold below.", Default: SearchAuto, Apply: config.NextMessage, Options: config.Options(
					config.Option{Value: SearchAuto, Title: "Automatic", About: "When tool definitions reach the context threshold"},
					config.Option{Value: SearchOn, Title: "Always", About: "Use search for every eligible tool"},
					config.Option{Value: SearchOff, Title: "Never", About: "Include all tools with every message"})},
			{Key: SearchShare, Title: "Context share", About: "Context fraction that triggers tool search.",
				Help: "The tool listing uses the same limit.", Default: 5.0, Counts: "percent",
				Least: config.Num(0), Most: config.Num(100), Apply: config.NextMessage, Advanced: true},
			{Key: SearchDefer, Title: "Always searched", About: "Tools to load through search instead of sending with every message.",
				Default: []string{}, Options: tools, Apply: config.NextMessage, Advanced: true},
			{Key: SearchListed, Title: "Always sent", About: "Tools to include with every message instead of loading through search.",
				Default: []string{}, Options: tools, Apply: config.NextMessage, Advanced: true},
			{Key: SearchListing, Title: "Listing", About: "Whether to list searchable tool names for the agent.",
				Default: SearchAuto, Apply: config.NewSessions, Advanced: true, Options: config.Options(
					config.Option{Value: SearchAuto, Title: "Automatic", About: "List names within the token limit"},
					config.Option{Value: SearchOn, Title: "Always", About: "List names, or server names only if space is limited"},
					config.Option{Value: SearchOff, Title: "Never", About: "Discover through search only"})},
			{Key: SearchListingTokens, Title: "Listing size", About: "Token limit for the tool listing.", Default: 4000,
				Counts: "tokens", Least: config.Num(200), Most: config.Num(60000), Apply: config.NewSessions, Advanced: true},
			{Key: SearchMost, Title: "Result limit", About: "Maximum tools per search.", Default: 25, Counts: "tools",
				Least: config.Num(1), Most: config.Num(50), Apply: config.NextMessage, Advanced: true},
			{Key: SearchDefault, Title: "Results", About: "Default number of search results.",
				Help: "Cannot exceed Result limit.", Default: 5, Counts: "tools", Least: config.Num(1), Most: config.Num(50),
				Apply: config.NextMessage, Advanced: true},
		},
	}})
}

// When the agent asks before it changes a file: each choice of Edit approval, which a code editor picks among for a session it follows
func Edits() []config.Option {
	return []config.Option{
		{Value: EditsOff, Title: "Never", About: "Change files without asking"},
		{Value: EditsAsk, Title: "Always", About: "Ask before every change to a file"},
		{Value: EditsWorkspace, Title: "Outside writable", About: "Ask outside the session's folder and the Writable folders"},
		{Value: EditsSession, Title: "Protected files only", About: "Ask for secret files and files under .git"},
	}
}
