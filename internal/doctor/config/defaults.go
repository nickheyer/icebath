package config

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Doctor",
		About: "Installation checks and repairs",
		Group: config.GroupApp,
		Order: 60,
		Settings: []config.Setting{
			{Key: Timeout, Title: "Check time", About: "How long one check may take before it is stopped.",
				Help: "Includes time waiting for network responses.", Default: 15 * time.Second,
				Min: config.Bound(time.Second), Max: config.Bound(10 * time.Minute), Advanced: true},
			{Key: LiveTimeout, Title: "Live check time", About: "How long one live check may take.",
				Default: 30 * time.Second, Min: config.Bound(time.Second), Max: config.Bound(10 * time.Minute), Advanced: true},
			{Key: RepairTimeout, Title: "Repair time", About: "How long one repair may take.",
				Default: 10 * time.Minute, Min: config.Bound(10 * time.Second), Max: config.Bound(2 * time.Hour), Advanced: true},
			{Key: Parallel, Title: "Checks at once", About: "Maximum number of checks to run concurrently.", Default: 8, Counts: "checks",
				Least: config.Num(1), Most: config.Num(64), Advanced: true},
			{Key: Dismissed, Title: "Dismissed findings", About: "Dismissed findings excluded from diagnostic totals.",
				Help: "Dismiss a finding with /doctor dismiss and bring it back with /doctor restore.", Default: []string{},
				Empty: true, Split: config.SplitLines, Entry: &config.Entry{Noun: "finding"}},
		},
	}})
}
