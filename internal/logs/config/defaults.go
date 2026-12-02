package config

import "github.com/nickheyer/icebath/v2/internal/config"

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Global: true,
		Title:  "Logs",
		About:  "The files icebath writes what it does to",
		Group:  config.GroupApp,
		Order:  62,
		Settings: []config.Setting{
			{Key: Level, Title: "Detail", About: "How much of what icebath does the log keeps.", Default: Info,
				Help: "Warnings and errors go to errors.log as well, whatever this says. With Everything or Finest detail, the terminal " +
					"shows the log too while the app is closed, unless On the terminal says otherwise.", Env: []string{"ICEBATH_LOG_LEVEL"},
				Options: config.Options(
					config.Option{Value: Trace, Title: "Finest detail",
						About: "Everything, and the finer steps of the libraries icebath is built on"},
					config.Option{Value: Debug, Title: "Everything", About: "Each step, for finding out what went wrong"},
					config.Option{Value: Info, Title: "What happens", About: "What starts, stops and changes, and every warning"},
					config.Option{Value: Warn, Title: "Warnings", About: "Only what went wrong or nearly did"},
					config.Option{Value: Error, Title: "Errors", About: "Only what failed"},
					config.Option{Value: Critical, Title: "What stopped", About: "Only what stopped icebath or a part of it"},
				)},
			{Key: Terminal, Title: "On the terminal", About: "How much of the log the terminal shows while the app is closed.",
				Help: "Automatic shows the log only while Detail is Everything or Finest detail, besides the warnings and errors of " +
					"icebath server, which has no screen. While the app is open, the files alone take it.", Default: "", Advanced: true,
				Options: config.Options(
					config.Option{Title: "Automatic", About: "All of it at Everything or finer, else what goes wrong in a server"},
					config.Option{Value: Trace, Title: "Finest detail", About: "Each step, and the finer ones libraries write"},
					config.Option{Value: Debug, Title: "Everything", About: "Each step as it is written"},
					config.Option{Value: Info, Title: "What happens", About: "What starts, stops and changes, and every warning"},
					config.Option{Value: Warn, Title: "Warnings", About: "Only what went wrong or nearly did"},
					config.Option{Value: Error, Title: "Errors", About: "Only what failed"},
					config.Option{Value: Critical, Title: "What stopped", About: "Only what stopped icebath or a part of it"},
					config.Option{Value: Off, Title: "Nothing", About: "The log goes to the files alone"},
				)},
			{Key: MaxSize, Title: "Size", About: "How large a log file grows before it is turned over.",
				Help: "The file moves aside and a new one starts.", Default: 5 << 20, Counts: config.Bytes, Least: config.Num(64 << 10),
				Advanced: true},
			{Key: Backups, Title: "Older files", About: "How many turned over files of each log are kept.", Default: 3, Counts: "files",
				Least: config.Num(0), Most: config.Num(50), Advanced: true},
			{Key: Apart, Title: "Parts kept apart", About: "Parts of icebath whose records also go to a file named for the part.",
				Help:    "A part is a folder of the code of icebath, such as gateway for the chat apps, whose records then go to gateway.log too.",
				Default: []string{"gateway"}, Zero: "None", Advanced: true},
			{Key: Chats, Title: "Read in chats", About: "Who may read the logs from a chat app, a code editor or the API.",
				Help: "They read the logs of the profile alone, every secret, email address and phone number in them masked.", Default: Admins,
				Options: config.Options(
					config.Option{Value: Nobody, Title: "Nobody", About: "The logs are read in the terminal app alone"},
					config.Option{Value: Admins, Title: "Command admins", About: "People who may run every command where they write"},
				)},
		},
	}})
}
