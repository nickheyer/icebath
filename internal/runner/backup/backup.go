package backup

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps declares runner state included in backups (run history, ledger, scripts, and manual service stop markers) while excluding
// ephemeral process locks and runtime files.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "runs", Title: "Runs"},
		{Path: "runs/executions.db", Kind: backup.State, Database: true, Title: "Run ledger"},
		{Path: "runs/live", Kind: backup.Never},
		{Path: "runs/places", Kind: backup.Never},
		{Path: "runs/*.lock", Kind: backup.Never},
		{Path: "scripts", Kind: backup.State, Title: "Job scripts"},
		{Path: "services/*.down", Shared: true, Kind: backup.State, Title: "Stopped services"},
		{Path: "services/*.ask", Shared: true, Kind: backup.Never},
		{Path: "services/live", Shared: true, Kind: backup.Never},
	}
}
