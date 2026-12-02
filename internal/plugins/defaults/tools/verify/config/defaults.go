package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: toolsconfig.Key,
		Title:  "Verification",
		About:  "Whether the agent checks its changes before it finishes",
		Order:  90,
		Settings: []config.Setting{
			{Key: OnStop, Title: "Check", About: "When the agent is asked to check its edits before it finishes a reply.", Default: Off,
				Options: config.Options(
					config.Option{Value: Auto, Title: "Automatic", About: "Everywhere except in chat apps"},
					config.Option{Value: On, Title: "Always", About: "After every reply that changed code"},
					config.Option{Value: Off, Title: "Never", About: "The agent is never asked to check"},
				)},
			{Key: Guidance, Title: "Advice", About: "Add advice on how to check the work to each reminder.", Default: true},
			{Key: MaxNudges, Title: "Reminders", About: "How many times in one reply the agent is reminded to check the work.", Default: 3,
				Zero: "Off", Counts: "reminders", Least: config.Num(0)},
			{Key: StopNudges, Title: "Check reminders", About: "How many times in one reply the agent is sent back to check files it changed.",
				Help: "Hooks and design packs remind it after these, as many times as Reminders says.", Default: 2, Zero: "Off",
				Counts: "reminders", Least: config.Num(0)},
			{Key: Kinds, Title: "Files to check", About: "Which kinds of changed files ask for a check before the agent finishes.",
				Default: []string{KindCode, KindConfig}, Zero: "None", Options: config.Options(
					config.Option{Value: KindCode, Title: "Code", About: "Source files of a program"},
					config.Option{Value: KindConfig, Title: "Configuration", About: "Settings files such as YAML, JSON or TOML"},
					config.Option{Value: KindProse, Title: "Prose", About: "Documentation and other text"},
				)},
			{Key: Words, Title: "Your check words", About: "Words of your own the agent is told in place of the built-in ones.",
				Help:    "The status and the changed files still come with them. A project's .icebath/verify.md wins over these in that project.",
				Default: "", Zero: "The built-in words", Advanced: true},
		},
	}})
}
