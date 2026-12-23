package cron

import (
	"context"
	"errors"
	"io/fs"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/server"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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

// Heal restores agent-job prompts that an update blanked or replaced with the job name, from earlier's copy of the job store taken
// before the update, and returns what it did for the update to report.
func (kept) Heal(ctx context.Context, cfg *config.Config, earlier func(rel string) ([]byte, error)) ([]string, error) {
	data, err := earlier("cron/jobs.json")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	restored, err := server.HealPrompts(ctx, cfg, data)
	if err != nil || len(restored) == 0 {
		return nil, err
	}
	return []string{"Restored the prompts of " + strs.Count(len(restored), "scheduled job") + " (" + strings.Join(restored, ", ") +
		") from the snapshot taken before the update: the update had replaced them with the job names."}, nil
}
