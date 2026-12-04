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
		About:  "Reminders to check changes before finishing",
		Order:  90,
		Settings: []config.Setting{
			{Key: OnStop, Title: "When to check", About: "When to remind the agent to check its edits.", Default: Off,
				Options: config.Options(
					config.Option{Value: Auto, Title: "Automatic", About: "Everywhere except in chat apps"},
					config.Option{Value: On, Title: "Always", About: "After every reply that changed code"},
					config.Option{Value: Off, Title: "Never"},
				)},
			{Key: Guidance, Title: "Guidance", About: "Include verification guidance in reminders.", Default: true},
			{Key: MaxNudges, Title: "Reminders", About: "Maximum hook and design-pack reminders per reply.", Default: 3,
				Counts: "reminders", Least: config.Num(0)},
			{Key: StopNudges, Title: "Check reminders", About: "Maximum file-check reminders per reply.",
				Help: "Hook and design-pack reminders follow these checks, up to the Reminders limit.", Default: 2,
				Counts: "reminders", Least: config.Num(0)},
			{Key: Kinds, Title: "Files to check", About: "File types that trigger verification reminders.",
				Default: []string{KindCode, KindConfig}, Options: config.Options(
					config.Option{Value: KindCode, Title: "Code", About: "Source code"},
					config.Option{Value: KindConfig, Title: "Configuration", About: "YAML, JSON and TOML files"},
					config.Option{Value: KindProse, Title: "Prose", About: "Documentation and other text"},
				)},
			{Key: Words, Title: "Custom instructions", About: "Replace the default verification instructions.",
				Help:    "Still includes status and changed files. A project's .icebath/verify.md overrides these instructions.",
				Default: "", Empty: true, Advanced: true},
		},
	}})
}
