package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Registers the settings of the audit, the checks it may skip read from the checks the profile has
func Register(cfg *config.Config, checks func(values *config.Config) []config.Option) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Security audit",
		About: "What makes icebath unsafe here, and what to do about it",
		Group: config.GroupSafety,
		Order: 30,
		Settings: []config.Setting{
			{Key: Startup, Title: "Audit at start", About: "Look for what makes icebath unsafe each time the server starts.",
				Help: "What it finds goes to the log, and you are told of the serious findings, each at most once a day.", Default: true},
			{Key: Interval, Title: "Audit again", About: "How often a server that keeps running looks again.",
				Help:    "Each audit asks OSV about the packages icebath runs, so flaws found after the server started are told too.",
				Default: 24 * time.Hour, Zero: "Only at start", Min: config.Bound(10 * time.Minute), Advanced: true},
			{Key: Notify, Title: "Tell me", About: "The least serious finding you are told of without opening the audit.",
				Help:    "You are told in the chat in front of you, or as a note when no chat is open. /security shows every finding.",
				Default: "high", Options: config.Options(
					config.Option{Value: "critical", Title: "Critical", About: "Only what lets anyone in, or known malware"},
					config.Option{Value: "high", Title: "High and up", About: "Also what lets others read your keys or run commands"},
					config.Option{Value: "medium", Title: "Medium and up", About: "Also doors left half open, such as an open group chat"},
					config.Option{Value: "low", Title: "Everything", About: "Every finding, the small ones too"},
					config.Option{Value: Never, Title: "Never", About: "Nothing, the findings wait in /security"},
				)},
			{Key: Skip, Title: "Skipped checks", About: "Checks the audit never runs.",
				Help:    "Such as security.advisories, which asks OSV about every package. A name and a dot skips every check that starts so.",
				Default: []string{}, Zero: "None", OptionsOf: checks, Entry: &config.Entry{Noun: "check"}, Advanced: true},
			{Key: Dismissed, Title: "Dismissed", About: "Findings you looked at and chose to keep, which the audit no longer counts.",
				Help: "Each is the id of a finding as /security lists it. Take one out to have it counted again.", Default: []string{},
				Zero: "None", Entry: &config.Entry{Noun: "finding"}, Advanced: true},
		},
	}})
}
