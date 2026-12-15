package config

import (
	"runtime"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// MaxWait is the maximum timeout supported across platforms: a DWORD of milliseconds on Windows, one year elsewhere.
var MaxWait = func() time.Duration {
	if runtime.GOOS == "windows" {
		return (0xFFFFFFFF - 1000) / 1000 * time.Second
	}
	return 365 * 24 * time.Hour
}()

func Register(cfg *config.Config, transports func(values *config.Config) []config.Option) {
	unattended := config.Options(
		config.Option{Value: Refuse, Title: "Deny", About: "Block every command that needs approval"},
		config.Option{Value: Allow, Title: "Approve", About: "Allow commands in unattended runs"},
		config.Option{Value: AskChannel, Title: "Channel", About: "Use the approval channel, or deny if it is unavailable"},
	)
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Approvals",
		About: "Allowed, blocked and risky commands",
		Group: config.GroupSafety,
		Order: 10,
		Settings: []config.Setting{
			{Key: Mode, Title: "Mode", About: "Whether the agent asks you before it runs a risky command.", Default: Smart, Slash: "approvals",
				Options: config.Options(Modes()...)},
			{Key: Allowlist, Title: "Allowed", About: "Commands and action kinds that run without asking.",
				Help: "An exact command, a glob pattern using *, or a risky action kind.", Default: []string{},
				Custom: true, Split: config.SplitLines, Entry: &config.Entry{Noun: "command or pattern"}},
			{Key: Deny, Title: "Blocked", About: "Commands that never run, even when asking is off.",
				Help: "Match the full command. Use * as a wildcard.", Default: []string{},
				Split: config.SplitLines, Entry: &config.Entry{Noun: "command or pattern"}},
			{Key: DestructiveConfirm, Title: "Confirm", About: "Confirm destructive commands.",
				Help: "ICEBATH_TUI_NO_CONFIRM=true disables confirmation regardless of this setting.", Default: true},
			{Key: Timeout, Title: "Timeout", About: "How long icebath waits for a response before denying the command.",
				Default: 5 * time.Minute, Min: config.Bound(0), Max: config.Bound(MaxWait)},
			{Key: SmartPolicy, Title: "Policy", About: "Custom rules for the approval model.",
				Help: "Added to the model's instructions.", Default: "", Advanced: true},
			{Key: DenialBreaker, Title: "Denials", About: "Stop the agent after the approval model denies this many requests in a row.", Default: 3,
				Empty: true, Counts: "denials", Advanced: true},
			{Key: CronMode, Title: "Scheduled", About: "Approval policy for risky commands in scheduled jobs.",
				Default: Refuse, Options: unattended, Advanced: true},
			{Key: SingleQueryMode, Title: "Oneshot", About: "Approval policy for single-question runs.",
				Default: Refuse, Options: unattended, Advanced: true},
			{Key: UnattendedMode, Title: "Unattended", About: "Approval policy for other unattended runs.",
				Default: Refuse, Options: unattended, Advanced: true},
			{Key: Transport, Title: "Channel", About: "Where icebath asks you to approve a command.", Default: Builtin, Advanced: true,
				OptionsOf: func(values *config.Config) []config.Option {
					return append([]config.Option{{Value: Builtin, Title: "Session"}}, transports(values)...)
				}},
			{Key: TransportFallback, Title: "Fallback", About: "What to do if the approval channel fails.", Default: Refuse,
				Advanced: true, Options: config.Options(
					config.Option{Value: Refuse, Title: "Deny", About: "Block the command"},
					config.Option{Value: Builtin, Title: "Session", About: "Ask in the session instead"},
				)},
			{Key: TransportBeside, Title: "Session too", About: "Ask in both the session and the channel. The first answer wins.",
				Help: "Unattended runs ask the channel only.", Default: false, Advanced: true},
			{Key: TransportKinds, Title: "Through the channel", About: "Approval types routed to the channel. Others stay in the session.",
				Default: []string{Commands, Code, Actions}, Advanced: true, Options: config.Options(
					config.Option{Value: Commands, Title: "Commands", About: "Risky commands the agent runs"},
					config.Option{Value: Code, Title: "Code", About: "Tool scripts outside command approval checks"},
					config.Option{Value: Actions, Title: "Actions", About: "Tool actions requiring approval"},
				)},
			{Key: TransportLasting, Title: "Persistent approvals", About: "Allow session-wide or permanent approvals through the channel.",
				Help: "When disabled, the channel offers only Allow once and Deny.", Default: false,
				Advanced: true},
			{Key: Approvers, Title: "Approvers", About: "Users who may answer approval prompts in chats.",
				Help:    "User IDs, one per line. A * lets any chat member answer, and with no IDs only the person who asked and chat admins can.",
				Default: []string{"*"}, Advanced: true, Split: config.SplitLines, Entry: &config.Entry{Noun: "user ID"}},
			{Key: ApproversOnly, Title: "Approvers only", About: "Only approvers may answer, not the requester.", Default: false,
				Advanced: true},
		},
	}})
}

// Modes returns the available approval modes for profiles and sessions along with their display titles.
func Modes() []config.Option {
	return []config.Option{
		{Value: Manual, Title: "Always", About: "Ask before every risky command"},
		{Value: Smart, Title: "Smart", About: "A helper model approves clearly safe commands"},
		{Value: Off, Title: "Never", About: "Skip approval requests. Blocked commands still cannot run"},
	}
}

// ModeBadge returns the short badge shown for a session with an explicit approval mode override, or "" when following the profile.
func ModeBadge(mode string) string {
	if mode == Off {
		return "Approvals skipped"
	}
	for _, option := range Modes() {
		if option.Value == mode {
			return "Approvals: " + option.Title
		}
	}
	return ""
}
