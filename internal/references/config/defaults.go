package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "References",
		About: "Attach files, diffs and other references",
		Group: config.GroupSessions,
		Order: 25,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Expand references", About: "Expand @file, @folder, @diff, @staged, @git and @url references in messages.",
				Help: "Plugins and extensions can add reference types. Type @ to see them.", Default: true,
				Apply: config.NextMessage},
			{Key: Max, Title: "Reference limit", About: "Maximum references per message. Extra references remain as text.",
				Default: DefaultMax, Counts: "references", Least: config.Num(1), Apply: config.NextMessage, Advanced: true},
			{Key: WarnShare, Title: "Warning threshold", About: "Context fraction used by attachments that triggers a warning.",
				Default: DefaultWarn, Counts: config.Share, Least: config.Num(0), Most: config.Num(1), Apply: config.NextMessage, Advanced: true},
			{Key: RefuseShare, Title: "Attachment limit", About: "Maximum context fraction attachments may use before a message is blocked.",
				Help: "Attach a few lines of a large file with @file:path:10-80 rather than all of it.", Default: DefaultRefuse,
				Counts: config.Share, Least: config.Num(0), Most: config.Num(1), Apply: config.NextMessage, Advanced: true},
			{Key: Outside, Title: "Outside paths", About: "Permission required to attach files outside the session folder.",
				Help: "Also applies to editors. Unattended runs and chat apps cannot attach files outside the session folder.", Default: OutsideAsk,
				Apply: config.NextMessage, Options: config.Options(
					config.Option{Value: OutsideAsk, Title: "Ask first", About: "Ask you before a file outside the folder is read"},
					config.Option{Value: OutsideAllow, Title: "Allow", About: "Read it without asking"},
					config.Option{Value: OutsideNever, Title: "Never", About: "Refuse every file outside the folder"},
				)},
			{Key: Chats, Title: "In chat apps", About: "Let people who write in chat apps attach files of the session's folder and web pages.",
				Help: "They reach the session's folder and the files sent in the chat alone, never what the chat may not be sent.", Default: true,
				Apply: config.NextMessage},
		},
	}})
}
