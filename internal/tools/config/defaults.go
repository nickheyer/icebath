package config

import "github.com/nickheyer/icebath/v2/internal/config"

// Registers the settings of the tools: tools lists every tool, sets the toolsets and tools of a profile a toolset may be made of, and places
// the places whose sessions get tools, such as the terminal app and each chat app
func Register(cfg *config.Config, tools func() []config.Option, sets func(values *config.Config) []config.Option, places func() []config.Option) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Tools",
		About: "Turn tools on or off and limit what they return",
		Group: config.GroupAbilities,
		Order: 10,
		Settings: []config.Setting{
			{Key: Disabled, Title: "Disabled", About: "Tools that the agent cannot use.", Default: []string{}, Options: tools, Custom: true},
			{Key: Toolsets, Title: "Own toolsets", About: "Toolsets of your own, each made of toolsets and tools.",
				Help:    "Such as research made of web, browser and vision. A toolset may hold another toolset, never itself.",
				Default: map[string]any{}, Zero: "None", Apply: config.NextMessage, Entry: &config.Entry{Noun: "toolset", Fields: []config.Setting{
					{Key: SetAbout, Title: "Description", About: "What the toolset is for.", Default: ""},
					{Key: SetMembers, Title: "Made of", About: "The toolsets and tools it holds, by name.", Default: []string{}, Need: true,
						NamesOf: sets},
				}}},
			{Key: Places, Title: "Places", About: "Which toolsets the sessions of each place get, such as a chat app or scheduled jobs.",
				Help:    "Each place starts from a toolset that suits it. Change one on the Tools screen, under Places.",
				Default: map[string]any{}, Zero: "As shipped", Apply: config.NextMessage, Custom: true,
				Entry: &config.Entry{Noun: "place", Names: places, Fields: []config.Setting{
					{Key: PlaceBase, Title: "Starts from", About: "The toolset the place starts from in place of the one it comes with.",
						Default: "", Zero: "As shipped", NamesOf: sets},
					{Key: PlaceOn, Title: "Turned on", About: "Toolsets and tools the place gets besides.", Default: []string{}, NamesOf: sets},
					{Key: PlaceOff, Title: "Turned off", About: "Toolsets and tools the place goes without.", Default: []string{}, NamesOf: sets},
				}}},
			{Key: Held, Title: "Held to toolsets", About: "Sessions keep to the toolsets below and to no others.", Default: false,
				Internal: true},
			{Key: Only, Title: "Toolsets held to", About: "The toolsets a run keeps the session to.", Default: []string{}, Internal: true},
			{Key: InlineDiffs, Title: "Diffs", About: "Show the changes to a file as a diff in the chat.", Default: true},
			{Key: InlineImages, Title: "Images", About: "How images are drawn in the windows: chats, files, screenshots and pets.",
				Help: "Automatic takes the best way your terminal answered it draws. The doctor says what it draws and why.", Default: ImagesAuto,
				Options: config.Options(
					config.Option{Value: ImagesAuto, Title: "Automatic", About: "The best way that this terminal draws"},
					config.Option{Value: ImagesKitty, Title: "Kitty", About: "Kitty graphics, in kitty, Ghostty, WezTerm and Konsole"},
					config.Option{Value: ImagesSixel, Title: "Sixel", About: "Sixel, in foot, xterm, WezTerm, Konsole and others"},
					config.Option{Value: ImagesITerm, Title: "iTerm2", About: "iTerm2 images, in iTerm2, WezTerm and mintty"},
					config.Option{Value: ImagesBlock, Title: "Blocks", About: "Colored text blocks, which every terminal draws"},
					config.Option{Value: ImagesOff, Title: "Off", About: "No images, only where they are kept"})},
			{Key: EditApproval, Title: "Edit approval", About: "When the agent asks you before it changes a file.",
				Help: "You are shown the change and answer for that one change. A code editor sets this for each session it follows.", Default: EditsOff,
				Options: config.Options(Edits()...)},
			{Key: RedactSecrets, Title: "Redact", About: "Hide API keys and tokens in what tools show the agent, such as files and search results.",
				Default: true, Env: []string{"ICEBATH_REDACT_SECRETS"}},
			{Key: TrustedWorkspaces, Title: "Trusted", About: "Folders where code checkers may run the project's own programs.",
				Help: "Such as npx tsc or rustfmt. The git worktree you work in is always trusted.", Default: []string{}, Entry: &config.Entry{Noun: "folder"},
				Path: &config.Path{Kind: config.PathFolder}},
			{Key: OutputMaxBytes, Title: "Output", About: "How much output of one command the agent reads.",
				Help: "Longer output keeps its start and end, and the middle is cut.", Default: 50000, Counts: "characters", Advanced: true},
			{Key: OutputMaxLines, Title: "Lines", About: "The most lines of a file that one read returns.", Default: 2000, Counts: "lines",
				Least: config.Num(1), Advanced: true},
			{Key: OutputMaxLineLength, Title: "Width", About: "How long a line of a file read may be before the rest is cut.", Default: 2000,
				Counts: "characters", Least: config.Num(1), Advanced: true},
			{Key: BudgetMCPResult, Title: "MCP", About: "How long an MCP tool result may be before it is saved to a file.", Default: 50000,
				Zero: "50,000 characters", Counts: "characters", Advanced: true},
		},
	}, {
		Key:    Search,
		Parent: Key,
		Title:  "Tool search",
		About:  "Find rarely used tools by search to save context",
		Order:  5,
		Settings: []config.Setting{
			{Key: SearchEnabled, Title: "When", About: "When the tools of a large catalog are found by search, not sent with every message.",
				Help: "The agent searches for them, reads how to call them and calls them through three tools of its own. Automatic does so once " +
					"they take the context share below.", Default: SearchAuto, Apply: config.NextMessage, Options: config.Options(
					config.Option{Value: SearchAuto, Title: "Automatic", About: "Once their definitions take the context share"},
					config.Option{Value: SearchOn, Title: "Always", About: "Whenever one of the tools is one that search finds"},
					config.Option{Value: SearchOff, Title: "Never", About: "Every tool is sent with every message"})},
			{Key: SearchShare, Title: "Context share", About: "Share of the context window the found tools may take before search is used.",
				Help: "The listing of the found tools is kept within it too.", Default: 5.0, Zero: "Any size", Counts: "percent",
				Least: config.Num(0), Most: config.Num(100), Apply: config.NextMessage, Advanced: true},
			{Key: SearchDefer, Title: "Always found by search", About: "Tools found by search though they would be sent with every message.",
				Default: []string{}, Options: tools, Apply: config.NextMessage, Advanced: true},
			{Key: SearchListed, Title: "Always sent", About: "Tools sent with every message though search would find them.",
				Help: "Such as the one tool of an MCP server that the agent uses all the time.", Default: []string{}, Options: tools,
				Apply: config.NextMessage, Advanced: true},
			{Key: SearchListing, Title: "Listing", About: "Whether the agent is told the names of the tools that search finds.",
				Default: SearchAuto, Apply: config.NewSessions, Advanced: true, Options: config.Options(
					config.Option{Value: SearchAuto, Title: "Automatic", About: "Named while the listing fits the size below"},
					config.Option{Value: SearchOn, Title: "Always", About: "Named, by server alone when nothing more fits"},
					config.Option{Value: SearchOff, Title: "Never", About: "Found by search alone"})},
			{Key: SearchListingTokens, Title: "Listing size", About: "Most tokens the listing of the found tools takes.", Default: 4000,
				Counts: "tokens", Least: config.Num(200), Most: config.Num(60000), Apply: config.NewSessions, Advanced: true},
			{Key: SearchMost, Title: "Most results", About: "Most tools one search may return.", Default: 25, Counts: "tools",
				Least: config.Num(1), Most: config.Num(50), Apply: config.NextMessage, Advanced: true},
			{Key: SearchDefault, Title: "Results", About: "How many tools a search returns when the agent asks for no number.",
				Help: "Never more than Most results.", Default: 5, Counts: "tools", Least: config.Num(1), Most: config.Num(50),
				Apply: config.NextMessage, Advanced: true},
		},
	}})
}

// When the agent asks before it changes a file: each choice of Edit approval, which a code editor picks among for a session it follows
func Edits() []config.Option {
	return []config.Option{
		{Value: EditsOff, Title: "Never", About: "Change files without asking"},
		{Value: EditsAsk, Title: "Always", About: "Ask before every change to a file"},
		{Value: EditsWorkspace, Title: "Outside the project", About: "Ask only outside the project and temporary folders"},
		{Value: EditsSession, Title: "Protected files only", About: "Ask only for files such as .env and those under .git"},
	}
}
