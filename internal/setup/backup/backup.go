package backup

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/setup"
)

type kept struct{}

// Register adds the setup progress file to what host backs up.
func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps tracks first-run setup progress so restored profiles preserve completed and interrupted setup state.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: setup.File, Kind: backup.State, Title: "First run"}}
}
