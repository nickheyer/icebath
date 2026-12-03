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
			{Key: Interval, Title: "Audit every", About: "How often a server looks for what makes icebath unsafe, from its start.",
				Help:    "Each audit asks OSV about the packages icebath runs. Serious findings are told to you at most once a day.",
				Default: time.Duration(0), Empty: true, Min: config.Bound(10 * time.Minute)},
			{Key: Notify, Title: "Tell me", About: "The least serious finding you are told of without opening the audit.",
				Help:    "You are told in the session in front of you, or as a note when no session is open. /security shows every finding.",
				Default: "high", Options: config.Options(
					config.Option{Value: "critical", Title: "Critical", About: "Only what lets anyone in, or known malware"},
					config.Option{Value: "high", Title: "High and up", About: "Also what lets others read your keys or run commands"},
					config.Option{Value: "medium", Title: "Medium and up", About: "Also doors left half open"},
					config.Option{Value: "low", Title: "Everything"},
					config.Option{Value: Never, Title: "Never", About: "Nothing, the findings wait in /security"},
				)},
			{Key: Skip, Title: "Skipped checks", About: "Checks the audit never runs.",
				Help:    "A name and a dot skips every check whose name starts with it.",
				Default: []string{}, Empty: true, OptionsOf: checks, Entry: &config.Entry{Noun: "check"}, Advanced: true},
			{Key: Dismissed, Title: "Dismissed", About: "Findings you looked at and chose to keep, which the audit no longer counts.",
				Help: "Each is the id of a finding as /security lists it. Take one out to have it counted again.", Default: []string{},
				Empty: true, Split: config.SplitLines, Entry: &config.Entry{Noun: "finding"}, Advanced: true},
		},
	}})
}
