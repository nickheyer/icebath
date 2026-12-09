package config

const (
	Key = "approvals"
	// Whether the agent asks before risky commands: manual, smart or off
	Mode = Key + ".mode"
	// Commands, command globs and kinds of risky action that run without asking
	Allowlist = Key + ".allowlist"
	// Command globs blocked always, even in yolo or with approvals off
	Deny = Key + ".deny"
	// Seconds a prompt waits for an answer before it is denied
	Timeout = Key + ".timeout"
	// Denials of the smart reviewer in a row after which the agent is told to stop trying
	DenialBreaker = Key + ".denial_breaker_threshold"
	// Rules the smart reviewer follows besides its own
	SmartPolicy = Key + ".smart_policy"
	// What risky commands do where nobody watches: in scheduled jobs, one-shot runs and unattended surfaces
	CronMode        = Key + ".cron_mode"
	SingleQueryMode = Key + ".single_query_mode"
	UnattendedMode  = Key + ".unattended_mode"
	// Ask before slash commands that delete or reset things
	DestructiveConfirm = Key + ".destructive_slash_confirm"
	// Channel prompts go through, and what a failed one falls back to
	Transport         = Key + ".transport"
	TransportFallback = Key + ".transport_fallback"
	// The prompt waits in the session too while the channel shows it, the first answer taken. The kinds of approval the channel takes, the
	// rest asked in the session. And whether an answer through it may last past that one time
	TransportBeside  = Key + ".transport_beside"
	TransportKinds   = Key + ".transport_kinds"
	TransportLasting = Key + ".transport_lasting"
	// User IDs of the people who may answer approval prompts in chats, anyone the chat admits when none are named. And whether only they
	// may, not the person who asked
	Approvers     = Key + ".approvers"
	ApproversOnly = Key + ".approvers_only"
)

// Kinds of approval a channel may take, as Through the channel lists them: the agent's risky commands, code a tool runs that reaches past
// the command checks, and actions a tool flagged, such as a change of a file outside the project
const (
	Commands = "commands"
	Code     = "code"
	Actions  = "actions"
)

// Values of the approval mode
const (
	Manual = "manual"
	Smart  = "smart"
	Off    = "off"
)

// Values of the modes where nobody watches: deny, approve, or ask through the channel of approvals alone, denied when it can't answer
const (
	Refuse     = "deny"
	Allow      = "approve"
	AskChannel = "channel"
)

// Transport of the prompt in the session itself, and the fallback to it
const Builtin = "builtin"

// Helper task smart approvals run on
const Task = "approval"

// Variable that turns the confirmation of destructive slash commands off when it is true
const NoConfirmEnv = "ICEBATH_TUI_NO_CONFIRM"

// Name of the switch that skips approvals in one session, what /yolo flips, as the Approvals page, the notes and /status say it
const SkipTitle = "Skip"

// Refusal of skipping approvals in a window that has no session yet
const NoSession = "This window has no session yet. Send a message first, then skip approvals in it."
