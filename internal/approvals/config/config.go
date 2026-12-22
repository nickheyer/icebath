package config

const (
	Key = "approvals"
	// Mode selects the approval policy: manual, smart, or off.
	Mode = Key + ".mode"
	// Allowlist lists commands, command globs, and risky action kinds allowed without prompting.
	Allowlist = Key + ".allowlist"
	// Deny lists command globs that are always blocked, even when approvals are skipped or off.
	Deny = Key + ".deny"
	// Timeout is the maximum wait duration before a prompt defaults to deny.
	Timeout = Key + ".timeout"
	// DenialBreaker is the consecutive smart-approval denial count that triggers a circuit breaker.
	DenialBreaker = Key + ".denial_breaker_threshold"
	// SmartPolicy provides additional operator rules for the smart-approval model.
	SmartPolicy = Key + ".smart_policy"
	// Policy settings for non-interactive runs: scheduled jobs, single-query runs, and unattended platforms.
	CronMode        = Key + ".cron_mode"
	SingleQueryMode = Key + ".single_query_mode"
	UnattendedMode  = Key + ".unattended_mode"
	// DestructiveConfirm controls confirmation prompts for destructive slash commands.
	DestructiveConfirm = Key + ".destructive_slash_confirm"
	// Transport selects the external approval channel and its fallback behavior on failure.
	Transport         = Key + ".transport"
	TransportFallback = Key + ".transport_fallback"
	// TransportBeside prompts in the session alongside the channel; TransportKinds filters routed types; TransportLasting allows persistent grants.
	TransportBeside  = Key + ".transport_beside"
	TransportKinds   = Key + ".transport_kinds"
	TransportLasting = Key + ".transport_lasting"
	// Approvers lists user IDs allowed to answer chat approval prompts; ApproversOnly excludes the requester.
	Approvers     = Key + ".approvers"
	ApproversOnly = Key + ".approvers_only"
)

// Approval categories that can be routed to an external channel.
const (
	Commands = "commands"
	Code     = "code"
	Actions  = "actions"
)

// Approval mode values.
const (
	Manual = "manual"
	Smart  = "smart"
	Off    = "off"
)

// Policy values for unattended contexts: deny, approve, or route to the approval channel.
const (
	Refuse     = "deny"
	Allow      = "approve"
	AskChannel = "channel"
)

// Builtin identifies the built-in session approval transport.
const Builtin = "builtin"

// Task is the auxiliary task name for smart approvals.
const Task = "approval"

// NoConfirmEnv disables destructive slash command confirmation when set to true.
const NoConfirmEnv = "ICEBATH_NO_CONFIRM"

// SkipTitle is the name of the per-session approval skip (/yolo) in the server's sentences.
const SkipTitle = "Skip"

// NoSession is returned when toggling session approvals without an active session.
const NoSession = "There is no active session yet. Send a message first, then skip approvals in this session."

// NoSessionMode is returned when setting a per-session approval mode without an active session.
const NoSessionMode = "There is no active session yet. Send a message first, then set the approval mode for this session."
