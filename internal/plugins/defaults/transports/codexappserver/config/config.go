package config

// Settings of the Codex app, the Codex program doing the agent's work for the providers whose request format names it
const (
	Key = "codex_app"
	// Program the app server is started from, the one the package manager finds when empty
	Program = Key + ".program"
	// The package manager installs Codex when it is missing
	Install = Key + ".install"
	// Folder Codex keeps its threads and settings in, Codex's own when empty
	Folder = Key + ".folder"
	// Whose sign-in the program uses: the account of the provider icebath keeps, or Codex's own
	SignIn = Key + ".signin"
	// What the commands Codex runs may do, and whether the workspace sandbox reaches the network
	Sandbox = Key + ".sandbox"
	Network = Key + ".network"
	// When Codex asks before it acts
	Asks = Key + ".asks"
	// Which of the session's tools the thread is offered
	Tools = Key + ".tools"
	// Which program runs the profile's MCP servers for the thread
	Servers = Key + ".servers"
	// When Codex compacts a long thread
	Compaction = Key + ".compaction"
	// How much of its reasoning Codex streams
	Summary = Key + ".summary"
	// Codex's own web search
	Search = Key + ".search"
	// Longest a turn may go without a word from the program
	Silence = Key + ".silence"
	// How long an app server serves nothing before it ends
	Idle = Key + ".idle"
)

// Whose sign-in the program uses
const (
	ByIcebath = "icebath"
	ByCodex   = "codex"
)

// What commands may do, as Codex names its sandboxes
const (
	ReadOnly   = "read-only"
	Workspace  = "workspace-write"
	FullAccess = "danger-full-access"
)

// When Codex asks, as Codex names its approval policies
const (
	OnRequest = "on-request"
	Untrusted = "untrusted"
	Never     = "never"
)

// Which tools of the session the thread is offered
const (
	Beside = "beside"
	All    = "all"
	None   = "none"
)

// Which program runs the profile's MCP servers for the thread: Codex runs those it can, icebath runs them all, or the thread gets none
const (
	ServersCodex   = "codex"
	ServersIcebath = "icebath"
	ServersOff     = "off"
)

// When Codex compacts a long thread
const (
	ByItself = "codex"
	Early    = "early"
	Off      = "off"
)

// How much reasoning Codex streams, as Codex names it
const (
	SummaryAuto     = "auto"
	SummaryConcise  = "concise"
	SummaryDetailed = "detailed"
	SummaryNone     = "none"
)

// Codex's own web search, as Codex names its modes
const (
	SearchOff    = "disabled"
	SearchCached = "cached"
	SearchLive   = "live"
)

// Name of the program, and of the package it comes in
const Name = "codex"

// Key of the model settings of a session its Codex thread is kept under
const ThreadKey = "codex_thread"

// Name of the log file of a profile the app servers write their standard error to
const LogName = "codex-app.log"

// Folder of a profile the index of the Codex threads of its sessions is kept in, and the file of the index
const (
	Kept      = "codex-app"
	IndexName = "threads.json"
)

// Kind of the screen of the Codex app, by which its slash word opens it
const Screen = "codexapp"
