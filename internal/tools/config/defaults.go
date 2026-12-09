package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/pictures"
)

// Registers the tool settings: tools lists every tool, sets lists the toolsets and tools in a profile that a toolset may contain, and places
// lists the places where sessions get tools, such as the terminal app and each chat app
func Register(cfg *config.Config, tools func() []config.Option, sets func(values *config.Config) []config.Option, places func() []config.Option) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Tools",
		About: "Enable tools and limit their output",
		Group: config.GroupAbilities,
		Order: 10,
		Settings: []config.Setting{
			{Key: Disabled, Title: "Disabled", About: "Disabled tools.", Default: []string{}, Options: tools, Custom: true},
			{Key: Toolsets, Title: "Custom toolsets", About: "Named groups of tools.",
				Default: map[string]any{}, Empty: true, Apply: config.NextMessage, Entry: &config.Entry{Noun: "toolset", Fields: []config.Setting{
					{Key: SetAbout, Title: "Description", About: "Toolset summary.", Default: ""},
					{Key: SetMembers, Title: "Contents", About: "Included tool and toolset names.", Default: []string{}, Need: true,
						NamesOf: sets},
				}}},
			{Key: Places, Title: "Places", About: "Per-environment toolsets.",
				Default: map[string]any{}, Empty: true, Apply: config.NextMessage, Custom: true,
				Entry: &config.Entry{Noun: "place", Names: places, Fields: []config.Setting{
					{Key: PlaceBase, Title: "Starts from", About: "Default base toolset.",
						Default: "", Empty: true, NamesOf: sets},
					{Key: PlaceOn, Title: "Turned on", About: "Enabled tools and toolsets.", Default: []string{}, NamesOf: sets},
					{Key: PlaceOff, Title: "Turned off", About: "Excluded tools and toolsets.", Default: []string{}, NamesOf: sets},
				}}},
			{Key: Held, Title: "Restrict toolsets", About: "Restrict sessions to listed toolsets.", Default: false,
				Internal: true},
			{Key: Only, Title: "Allowed toolsets", About: "Permitted toolsets for the session.", Default: []string{}, Internal: true},
			{Key: InlineDiffs, Title: "Diffs", About: "Show file changes as diffs.", Default: true},
			{Key: InlineImages, Title: "Images", About: "Terminal inline image protocol.",
				Default: pictures.Auto,
				Options: config.Options(
					config.Option{Value: pictures.Auto, Title: "Automatic", About: "Best supported format"},
					config.Option{Value: pictures.Kitty, Title: "Kitty", About: "Kitty graphics protocol"},
					config.Option{Value: pictures.Sixel, Title: "Sixel", About: "Sixel graphics protocol"},
					config.Option{Value: pictures.ITerm, Title: "iTerm2", About: "iTerm2 inline images"},
					config.Option{Value: pictures.Blocks, Title: "Blocks", About: "Unicode color blocks"},
					config.Option{Value: pictures.Off, Title: "Off", About: "Show file paths only"})},
			{Key: EditApproval, Title: "Edit approval", About: "Confirm before editing files.",
				Default: EditsWorkspace,
				Options: config.Options(Edits()...)},
			{Key: RedactSecrets, Title: "Redact", About: "Mask secrets in tool output.",
				Default: true, Env: []string{"ICEBATH_REDACT_SECRETS"}},
			{Key: RedactPhones, Title: "Phone numbers", About: "Mask phone numbers in replies and chat messages.", Default: true,
				Help: "Off shows phone numbers in replies and chat messages. Every other secret stays masked, and logs and tool output still mask them."},
			{Key: TrustedWorkspaces, Title: "Trusted", About: "Trusted project directories.",
				Help: "Current git worktrees are always trusted.", Default: []string{}, Entry: &config.Entry{Noun: "folder"},
				Path: &config.Path{Kind: config.PathFolder}, Split: config.SplitLines},
			{Key: OutputMaxBytes, Title: "Output", About: "Maximum command output size.",
				Default: 50000, Counts: "characters", Advanced: true},
			{Key: OutputMaxLines, Title: "Lines", About: "Maximum lines per file read.", Default: 2000, Counts: "lines",
				Least: config.Num(1), Advanced: true},
			{Key: OutputMaxLineLength, Title: "Width", About: "Maximum characters per line read.", Default: 2000,
				Counts: "characters", Least: config.Num(1), Advanced: true},
			{Key: BudgetMCPResult, Title: "MCP", About: "Size threshold for spilling MCP output.", Default: 50000,
				Counts: "characters", Least: config.Num(1), Advanced: true},
		},
	}, {
		Key:    Search,
		Parent: Key,
		Title:  "Tool search",
		About:  "Load rarely used tools on demand",
		Order:  5,
		Settings: []config.Setting{
			{Key: SearchEnabled, Title: "Mode", About: "When to defer tools to search.",
				Default: SearchAuto, Apply: config.NextMessage, Options: config.Options(
					config.Option{Value: SearchAuto, Title: "Automatic", About: "Above context share threshold"},
					config.Option{Value: SearchOn, Title: "Always", About: "Defer all eligible tools"},
					config.Option{Value: SearchOff, Title: "Never", About: "Include all tools directly"})},
			{Key: SearchShare, Title: "Context share", About: "Context threshold triggering tool search.",
				Default: 5.0, Counts: "percent",
				Least: config.Num(0), Most: config.Num(100), Apply: config.NextMessage, Advanced: true},
			{Key: SearchDefer, Title: "Always searched", About: "Tools always loaded via search.",
				Default: []string{}, Options: tools, Apply: config.NextMessage, Advanced: true},
			{Key: SearchListed, Title: "Always sent", About: "Tools always included directly.",
				Default: []string{}, Options: tools, Apply: config.NextMessage, Advanced: true},
			{Key: SearchListing, Title: "Listing", About: "List searchable tool names.",
				Default: SearchAuto, Apply: config.NewSessions, Advanced: true, Options: config.Options(
					config.Option{Value: SearchAuto, Title: "Automatic", About: "Include when within token limit"},
					config.Option{Value: SearchOn, Title: "Always", About: "Include names or server groups"},
					config.Option{Value: SearchOff, Title: "Never", About: "Discover via search only"})},
			{Key: SearchListingTokens, Title: "Listing size", About: "Max tokens for tool name listing.", Default: 4000,
				Counts: "tokens", Least: config.Num(200), Most: config.Num(60000), Apply: config.NewSessions, Advanced: true},
			{Key: SearchMost, Title: "Result limit", About: "Max tools per search.", Default: 25, Counts: "tools",
				Least: config.Num(1), Most: config.Num(50), Apply: config.NextMessage, Advanced: true},
			{Key: SearchDefault, Title: "Results", About: "Default results per search.",
				Default: 5, Counts: "tools", Least: config.Num(1), Most: config.Num(50),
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
		{Value: EditsSession, Title: "Protected files", About: "Ask for secret files and files under .git"},
	}
}
