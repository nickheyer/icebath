package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// The runs of the profile that ended, the ledger of every attempt of its runs and deliveries with the results waiting to be delivered, and
// the scripts its jobs run before their runs, and for every profile the services a person took down; the runs going on, the places of its
// limit, the claim on its schedules, the state of the services of each icebath and the asks of one icebath of another belong to the
// icebaths running now and never to a backup
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "runs", Title: "Runs"},
		{Path: "runs/executions.db", Kind: backup.State, Database: true, Title: "Ledger of runs"},
		{Path: "runs/live", Kind: backup.Never},
		{Path: "runs/places", Kind: backup.Never},
		{Path: "runs/*.lock", Kind: backup.Never},
		{Path: "scripts", Kind: backup.State, Title: "Scripts of jobs"},
		{Path: "services/*.down", Shared: true, Kind: backup.State, Title: "Services taken down"},
		{Path: "services/*.ask", Shared: true, Kind: backup.Never},
		{Path: "services/live", Shared: true, Kind: backup.Never},
	}
}
