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
		About: "Security issues and recommended fixes",
		Group: config.GroupSafety,
		Order: 30,
		Settings: []config.Setting{
			{Key: Interval, Title: "Audit interval", About: "Time between security audits, starting at server launch.",
				Help:    "Checks installed packages against OSV. Reports serious issues at most once a day.",
				Default: time.Duration(0), Empty: true, Min: config.Bound(10 * time.Minute)},
			{Key: Notify, Title: "Alert severity", About: "Minimum severity for automatic alerts.",
				Help:    "Alerts appear in the active session, or as a notification if none is open. View all findings in /security.",
				Default: "high", Options: config.Options(
					config.Option{Value: "critical", Title: "Critical", About: "Unrestricted access or known malware"},
					config.Option{Value: "high", Title: "High", About: "Also key exposure or unauthorized command execution"},
					config.Option{Value: "medium", Title: "Medium", About: "Also moderate security risks"},
					config.Option{Value: "low", Title: "Low", About: "Every finding"},
					config.Option{Value: Never, Title: "Never", About: "View findings manually in /security"},
				)},
			{Key: Skip, Title: "Skipped checks", About: "Checks the audit never runs.",
				Help:    "Use a name followed by a dot to skip all checks with that prefix.",
				Default: []string{}, Empty: true, OptionsOf: checks, Entry: &config.Entry{Noun: "check"}, Advanced: true},
			{Key: Dismissed, Title: "Dismissed", About: "Dismissed findings excluded from audit totals.",
				Help: "Use finding IDs from /security. Remove an ID to include that finding again.", Default: []string{},
				Empty: true, Split: config.SplitLines, Entry: &config.Entry{Noun: "finding"}, Advanced: true},
		},
	}})
}
