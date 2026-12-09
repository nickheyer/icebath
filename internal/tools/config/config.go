package config

const (
	Key                 = "tools"
	Disabled            = Key + ".disabled"
	OutputMaxBytes      = Key + ".output.max_bytes"
	OutputMaxLineLength = Key + ".output.max_line_length"
	OutputMaxLines      = Key + ".output.max_lines"
	// Mask API keys and tokens in tool output before the model reads it
	RedactSecrets = Key + ".redact_secrets"
	// Mask phone numbers in the model's replies and in text sent to chat apps; logs and tool output mask them whatever it says
	RedactPhones = Key + ".redact_phone_numbers"
	// Folders where linters and code checkers may run the folder's own toolchains, beside the git worktrees the user works in
	TrustedWorkspaces = Key + ".trusted_workspaces"
	// Changes to files shown as a diff in the transcript
	InlineDiffs = Key + ".inline_diffs"
	// Pictures tools made or looked at drawn in the transcript, and how: one of the ways pkg/pictures lists
	InlineImages = Key + ".inline_images"
	// Largest result of an MCP tool kept in the session before it is saved to a file
	BudgetMCPResult = Key + ".budget.mcp_result_size_chars"
	// Whether the agent asks before it changes a file, and when
	EditApproval = Key + ".edit_approval"
	// Timeout limit for a foreground command: a command asking for more runs in the background
	MaxForeground = Key + ".terminal.max_foreground_timeout"
)

// Tool search: when a large tool catalog is searched instead of being sent with every request, which tools it covers, and how much about
// them the agent learns up front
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

// Toolsets: the composites a user makes, and the tools that sessions get in each place
const (
	// A user's own toolsets by name, each made of toolsets, composites and single tools
	Toolsets = Key + ".toolsets"
	// Changes each place makes to the tools from its bundle, by place name: the toolset it starts from, and toolsets turned on and off
	// there
	Places = Key + ".platform_toolsets"
	// Held keeps the session to the toolsets in Only instead of its place's toolsets, the same as a run that names toolsets
	Held = Key + ".held"
	Only = Key + ".only"
)

// Fields in a user's own toolset and in a place's changes to its tools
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

// EditsOff, EditsAsk, EditsWorkspace and EditsSession are the tools.edit_approval values.
const (
	EditsOff       = "off"
	EditsAsk       = "ask"
	EditsWorkspace = "workspace_session"
	EditsSession   = "session"
)
