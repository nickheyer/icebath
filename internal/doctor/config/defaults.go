package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Doctor",
		About: "How icebath checks this install and what it repairs",
		Group: config.GroupApp,
		Order: 60,
		Settings: []config.Setting{
			{Key: Timeout, Title: "Check time", About: "How long one check may take before it is stopped.",
				Help: "A check that reaches a service over the network counts its wait for the answer too.", Default: 15 * time.Second,
				Min: config.Bound(time.Second), Max: config.Bound(10 * time.Minute), Advanced: true},
			{Key: LiveTimeout, Title: "Live check time", About: "How long one live check may take, such as a short reply of a model.",
				Default: 30 * time.Second, Min: config.Bound(time.Second), Max: config.Bound(10 * time.Minute), Advanced: true},
			{Key: RepairTimeout, Title: "Repair time", About: "How long one repair may take, such as a program downloaded again.",
				Default: 10 * time.Minute, Min: config.Bound(10 * time.Second), Max: config.Bound(2 * time.Hour), Advanced: true},
			{Key: Parallel, Title: "Checks at once", About: "How many checks run at the same time.", Default: 8, Counts: "checks",
				Least: config.Num(1), Most: config.Num(64), Advanced: true},
			{Key: Dismissed, Title: "Dismissed findings", About: "Findings you accept as they are, which the doctor no longer counts.",
				Help: "Dismiss one from the Doctor page or with /doctor dismiss, and take it back with /doctor restore.", Default: []string{},
				Zero: "None", Entry: &config.Entry{Noun: "finding"}},
		},
	}})
}
