package config

import (
	"runtime"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Longest wait every platform can express: a DWORD of milliseconds on Windows, a year elsewhere
var maxWait = func() time.Duration {
	if runtime.GOOS == "windows" {
		return (0xFFFFFFFF - 1000) / 1000 * time.Second
	}
	return 365 * 24 * time.Hour
}()

func Register(cfg *config.Config, transports func(values *config.Config) []config.Option) {
	unattended := config.Options(
		config.Option{Value: Refuse, Title: "Deny", About: "Block every command that needs approval"},
		config.Option{Value: Allow, Title: "Approve", About: "Run those commands with nobody watching"},
		config.Option{Value: AskChannel, Title: "Ask the channel", About: "Ask through the channel of approvals, denied when it can't answer"},
	)
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Approvals",
		About: "When the agent must ask before it runs a command",
		Group: config.GroupSafety,
		Order: 10,
		Settings: []config.Setting{
			{Key: Mode, Title: "Mode", About: "Whether the agent asks you before it runs a risky command.", Default: Smart, Slash: "approvals",
				Options: config.Options(
					config.Option{Value: Manual, Title: "Always", About: "Ask before every risky command"},
					config.Option{Value: Smart, Title: "Smart", About: "A helper model lets clearly safe commands through"},
					config.Option{Value: Off, Title: "Never", About: "Run every command without asking"},
				)},
			{Key: Allowlist, Title: "Allowed", About: "Commands and kinds of action that run without asking.",
				Help: "An exact command, a pattern such as git push * where * stands for anything, or a kind of risky action.", Default: []string{},
				Custom: true, Entry: &config.Entry{Noun: "command or pattern"}},
			{Key: Deny, Title: "Blocked", About: "Commands that never run, even when asking is off.",
				Help: "A pattern such as rm -rf * is matched against the whole command.", Default: []string{},
				Entry: &config.Entry{Noun: "command or pattern"}},
			{Key: DestructiveConfirm, Title: "Confirm", About: "Ask before commands that delete or reset things, such as /undo.",
				Help: "The variable ICEBATH_TUI_NO_CONFIRM set to true turns asking off whatever this says.", Default: true},
			{Key: Timeout, Title: "Timeout", About: "How long icebath waits for your answer before it denies the command.",
				Default: 5 * time.Minute, Zero: "Denied at once", Min: config.Bound(0), Max: config.Bound(maxWait)},
			{Key: SmartPolicy, Title: "Policy", About: "Rules of your own for the helper model that checks risky commands.",
				Help: "Free text added to the instructions of that model.", Default: "", Advanced: true},
			{Key: DenialBreaker, Title: "Denials", About: "How many smart denials in a row make the agent stop trying.", Default: 3,
				Zero: "No limit", Counts: "denials", Advanced: true},
			{Key: CronMode, Title: "Scheduled", About: "What happens to risky commands in scheduled jobs, where nobody can answer.",
				Default: Refuse, Options: unattended, Advanced: true},
			{Key: SingleQueryMode, Title: "Oneshot", About: "What happens to risky commands in a run that answers one question and ends.",
				Default: Refuse, Options: unattended, Advanced: true},
			{Key: UnattendedMode, Title: "Unattended", About: "What happens to risky commands in places nobody answers, such as webhooks.",
				Default: Refuse, Options: unattended, Advanced: true},
			{Key: Transport, Title: "Channel", About: "Where icebath asks you to approve a command.", Default: Builtin, Advanced: true,
				OptionsOf: func(values *config.Config) []config.Option {
					return append([]config.Option{{Value: Builtin, Title: "Chat", About: "You are asked in the chat"}}, transports(values)...)
				}},
			{Key: TransportFallback, Title: "Fallback", About: "What happens when asking in the chosen place fails.", Default: Refuse,
				Advanced: true, Options: config.Options(
					config.Option{Value: Refuse, Title: "Deny", About: "Block the command"},
					config.Option{Value: Builtin, Title: "Chat", About: "Ask in the chat instead"},
				)},
			{Key: TransportBeside, Title: "Also in the chat", About: "Ask in the chat as well as through the channel, and take the first answer.",
				Help: "Off, the channel alone asks while it is chosen. An answer in one place takes the question back from the other. Where " +
					"nobody watches, such as a scheduled job set to Ask the channel, the channel alone asks either way.",
				Default: false, Advanced: true},
			{Key: TransportKinds, Title: "Through the channel", About: "The kinds of approval the channel may answer, the rest asked in the chat.",
				Default: []string{Commands, Code, Actions}, Advanced: true, Options: config.Options(
					config.Option{Value: Commands, Title: "Commands", About: "Risky commands the agent runs"},
					config.Option{Value: Code, Title: "Code", About: "Scripts a tool runs that reach past the command checks"},
					config.Option{Value: Actions, Title: "Actions", About: "Actions a tool flagged, such as a change of a file"},
				)},
			{Key: TransportLasting, Title: "Lasting answers", About: "Let an answer through the channel allow a command for the session or for good.",
				Help: "Off, the channel offers Allow once and Deny alone, so nothing it answers lasts past that one time.", Default: false,
				Advanced: true},
		},
	}})
}
