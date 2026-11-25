package config

const (
	Key                 = "tools"
	Disabled            = Key + ".disabled"
	OutputMaxBytes      = Key + ".output.max_bytes"
	OutputMaxLineLength = Key + ".output.max_line_length"
	OutputMaxLines      = Key + ".output.max_lines"
	// Mask API keys and tokens in what tools hand the model
	RedactSecrets = Key + ".redact_secrets"
	// Folders whose own toolchains linters and code checkers may run, beside the git worktrees the user works in
	TrustedWorkspaces = Key + ".trusted_workspaces"
	// Changes to files shown as a diff in the transcript
	InlineDiffs = Key + ".inline_diffs"
	// Pictures tools made or looked at drawn in the transcript, and how
	InlineImages = Key + ".inline_images"
	// Largest result of an MCP tool kept in the chat before it is saved to a file
	BudgetMCPResult = Key + ".budget.mcp_result_size_chars"
	// Whether the agent asks before it changes a file, and when
	EditApproval = Key + ".edit_approval"
	// Longest timeout a foreground command may ask for, past which it runs in the background
	MaxForeground = Key + ".terminal.max_foreground_timeout"
)

// Tool search: when the tools of a large catalog are found by search in place of being sent with every request, which of them, and how
// much of them the agent is told up front
const (
	Search              = Key + ".tool_search"
	SearchEnabled       = Search + ".enabled"
	SearchDefer         = Search + ".defer"
	SearchListed        = Search + ".listed"
	SearchListing       = Search + ".listing"
	SearchListingTokens = Search + ".listing_max_tokens"
	SearchMost          = Search + ".max_search_limit"
	SearchDefault       = Search + ".search_default_limit"
	SearchShare         = Search + ".threshold_pct"
)

// Toolsets: the composites a person makes, and what the sessions of each place get of the tools
const (
	// A person's own toolsets by name, each made of toolsets, composites and single tools
	Toolsets = Key + ".toolsets"
	// What each place changes of the tools its bundle gives it, by the place's name: the toolset it starts from, and toolsets turned on
	// and off there
	Places = Key + ".platform_toolsets"
	// The session keeps to the toolsets of Only in place of those of its place, as a run that names toolsets holds it
	Held = Key + ".held"
	Only = Key + ".only"
)

// Fields of a person's own toolset, and of a place's change of its tools
const (
	SetAbout   = "about"
	SetMembers = "members"
	PlaceBase  = "toolset"
	PlaceOn    = "on"
	PlaceOff   = "off"
)

// Ways tools.tool_search.enabled and tools.tool_search.listing take: as the size of the catalog says, always, never
const (
	SearchAuto = "auto"
	SearchOn   = "on"
	SearchOff  = "off"
)

// Ways tools.edit_approval asks about changes to files: never, before each one, only outside the folder the session works in and the
// folders for temporary files, or only for the files that are always asked about once any are: those under a folder of git or of SSH
// and those named as the files that hold keys are
const (
	EditsOff       = "off"
	EditsAsk       = "ask"
	EditsWorkspace = "workspace_session"
	EditsSession   = "session"
)

// Ways tools.inline_images draws pictures, the values pkg/ui/gfx names its modes by
const (
	ImagesAuto  = "auto"
	ImagesKitty = "kitty"
	ImagesSixel = "sixel"
	ImagesITerm = "iterm"
	ImagesBlock = "unicode"
	ImagesOff   = "off"
)
