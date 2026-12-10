package cron

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// Keeps returns the scheduled job state, notes, incidents, provider rate-limit delays, and run output paths included in backups.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "cron/jobs.json", Kind: backup.State, Title: "Scheduled jobs"},
		{Path: "cron/notepad", Kind: backup.State, Title: "Scheduled jobs"},
		{Path: "cron/incidents.json", Kind: backup.State, Title: "Scheduled jobs"},
		{Path: "cron/holds.json", Kind: backup.State, Title: "Scheduled jobs"},
		{Path: "cron/output", Title: "Output of scheduled jobs"},
	}
}
