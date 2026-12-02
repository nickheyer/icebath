package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/setup"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// How far the first run of the profile got, so a restored profile neither asks again what was settled nor forgets a run interrupted
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: setup.File, Kind: backup.State, Title: "First run"}}
}
