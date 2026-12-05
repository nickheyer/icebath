package config

import "github.com/nickheyer/icebath/v2/internal/config"

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Global: true,
		Title:  "Logs",
		About:  "Level, file size and retention",
		Group:  config.GroupApp,
		Order:  62,
		Settings: []config.Setting{
			{Key: Level, Title: "Log level", About: "Minimum severity to write to log files.", Default: Info,
				Help: "Warnings and errors also go to errors.log. Debug and Trace enable terminal output when the app is closed, unless Terminal output overrides it.", Env: []string{"ICEBATH_LOG_LEVEL"},
				Options: config.Options(
					config.Option{Value: Trace, Title: "Trace",
						About: "All messages, including detailed library traces"},
					config.Option{Value: Debug, Title: "Debug", About: "Detailed messages for troubleshooting"},
					config.Option{Value: Info, Title: "Info", About: "Lifecycle events, warnings, and errors"},
					config.Option{Value: Warn, Title: "Warnings"},
					config.Option{Value: Error, Title: "Errors"},
					config.Option{Value: Critical, Title: "Critical", About: "Only failures that stop icebath or a component"},
				)},
			{Key: Terminal, Title: "Terminal output", About: "Minimum log severity to show in the terminal when the app is closed.",
				Help: "Automatic shows terminal logs at Debug or Trace, and server warnings and errors at other levels. While the app is open, logs go only to files.", Default: Auto, Advanced: true,
				Options: config.Options(
					config.Option{Value: Auto, Title: "Automatic", About: "Full output at Debug or Trace, server warnings and errors otherwise"},
					config.Option{Value: Trace, Title: "Trace", About: "All messages, including detailed library traces"},
					config.Option{Value: Debug, Title: "Debug", About: "Detailed messages for troubleshooting"},
					config.Option{Value: Info, Title: "Info", About: "Lifecycle events, warnings, and errors"},
					config.Option{Value: Warn, Title: "Warnings"},
					config.Option{Value: Error, Title: "Errors"},
					config.Option{Value: Critical, Title: "Critical", About: "Only failures that stop icebath or a component"},
					config.Option{Value: Off, Title: "Off", About: "Write logs only to files"},
				)},
			{Key: MaxSize, Title: "File size", About: "Maximum log file size before rotation.",
				Help: "Rotated files are archived and a new log starts.", Default: 5 << 20, Counts: config.Bytes, Least: config.Num(64 << 10),
				Advanced: true},
			{Key: Backups, Title: "Retained files", About: "Number of rotated files to keep per log.", Default: 3, Counts: "files",
				Least: config.Num(0), Most: config.Num(50), Advanced: true},
			{Key: Apart, Title: "Component logs", About: "Components to log in separate files.",
				Help:    "Use component names from the source folders. Each also writes to <component>.log.",
				Default: []string{"gateway"}, Empty: true, Advanced: true},
			{Key: Chats, Title: "Remote access", About: "Who can read logs through chat apps, editors, or the API.",
				Help: "Access is limited to profile logs, with secrets, email addresses, and phone numbers masked.", Default: Admins,
				Options: config.Options(
					config.Option{Value: Nobody, Title: "Nobody", About: "Allow access only through the terminal app"},
					config.Option{Value: Admins, Title: "Command admins", About: "Users with full command access in that context"},
				)},
		},
	}})
}
