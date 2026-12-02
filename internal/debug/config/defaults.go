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
		About:  "What a report shared for help holds and where it goes",
		Group:  config.GroupApp,
		Order:  63,
		Settings: []config.Setting{
			{Key: Lines, Title: "Log lines", About: "How many lines of the end of each log the report holds.", Default: 200, Counts: "lines",
				Least: config.Num(10), Most: config.Num(5000)},
			{Key: Retention, Title: "Kept online", About: "How long a shared report stays online before it is deleted.",
				Help: "A service that can't delete a paste is asked to drop it after this many whole days.", Default: 6 * time.Hour,
				Min: config.Bound(10 * time.Minute), Max: config.Bound(30 * 24 * time.Hour)},
			{Key: Services, Title: "Paste services", About: "The services a report is uploaded to, the next tried when one fails.",
				Help: "Those not listed are tried after the listed ones.", Default: []string{}, Zero: "All in order", Options: services,
				Ordered: true, Advanced: true},
			{Key: Timeout, Title: "Upload time", About: "How long one upload may take before the next service is tried.",
				Default: 30 * time.Second, Min: config.Bound(time.Second), Max: config.Bound(5 * time.Minute), Advanced: true},
			{Key: Whole, Title: "Whole log size", About: "How much of the end of a log is shared whole beside the report.",
				Default: 512 << 10, Counts: config.Bytes, Least: config.Num(16 << 10), Most: config.Num(8 << 20), Advanced: true},
		},
	}})
}
