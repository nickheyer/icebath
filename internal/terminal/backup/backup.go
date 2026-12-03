package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// What the commands of the profile keep: the home folder and the programs the profile gives them, and what background processes left;
// the processes running now and the sandboxes they run in belong to this computer alone
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "home", Title: "Home of commands"},
		{Path: "bin", Title: "Programs of the profile"},
		{Path: "jobs", Kind: backup.Never},
		{Path: "sandboxes", Kind: backup.Never},
		{Path: "sandboxes", Shared: true, Kind: backup.Never},
	}
}
