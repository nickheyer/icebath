package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Registers the settings of the debug report, the paste services it may list read each time they are shown
func Register(cfg *config.Config, services func() []config.Option) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Global: true,
		Title:  "Debug report",
		About:  "Log lines and paste services",
		Group:  config.GroupApp,
		Order:  63,
		Settings: []config.Setting{
			{Key: Lines, Title: "Log lines", About: "Recent lines to include from each log.", Default: 200, Counts: "lines",
				Least: config.Num(10), Most: config.Num(5000)},
			{Key: Retention, Title: "Online retention", About: "How long to keep uploaded reports.",
				Help: "For services without deletion support, requests expiry in whole days.", Default: 6 * time.Hour,
				Min: config.Bound(10 * time.Minute), Max: config.Bound(30 * 24 * time.Hour)},
			{Key: Services, Title: "Paste services", About: "Upload services in preferred order.",
				Help: "Unlisted services are tried last.", Default: []string{}, Empty: true, Options: services,
				Ordered: true, Advanced: true},
			{Key: Timeout, Title: "Upload timeout", About: "Maximum upload time before trying the next service.",
				Default: 30 * time.Second, Min: config.Bound(time.Second), Max: config.Bound(5 * time.Minute), Advanced: true},
			{Key: Whole, Title: "Log attachment size", About: "Maximum size of recent log content attached to the report.",
				Default: 512 << 10, Counts: config.Bytes, Least: config.Num(16 << 10), Most: config.Num(8 << 20), Advanced: true},
		},
	}})
}
