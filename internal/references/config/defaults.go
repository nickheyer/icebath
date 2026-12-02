package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "References",
		About: "What @file, @diff and the other @ words attach",
		Group: config.GroupSessions,
		Order: 25,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Expand references", About: "Attach what @file, @folder, @diff, @staged, @git and @url name in a message.",
				Help: "Plugins and extensions can bring more of them. Type @ in a chat to see every one.", Default: true,
				Apply: config.NextMessage},
			{Key: Max, Title: "Most per message", About: "References one message attaches at most, the rest left as written.",
				Default: DefaultMax, Counts: "references", Least: config.Num(1), Apply: config.NextMessage, Advanced: true},
			{Key: WarnShare, Title: "Warn at share", About: "Share of the model's window attached at which you and the model are warned.",
				Default: DefaultWarn, Counts: config.Share, Least: config.Num(0), Most: config.Num(1), Apply: config.NextMessage, Advanced: true},
			{Key: RefuseShare, Title: "Refuse at share", About: "Share of the model's window past which a message is not sent at all.",
				Help: "Attach a few lines of a large file with @file:path:10-80 rather than all of it.", Default: DefaultRefuse,
				Counts: config.Share, Least: config.Num(0), Most: config.Num(1), Apply: config.NextMessage, Advanced: true},
			{Key: Outside, Title: "Paths outside the folder", About: "What a file outside the session's folder needs to be attached in this app.",
				Help: "Code editors follow it too. Runs nobody watches never attach such a file, and chat apps never do.", Default: OutsideAsk,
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
