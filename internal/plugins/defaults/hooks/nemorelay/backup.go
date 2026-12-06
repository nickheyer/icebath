package nemorelay

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	nemorelayconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// The profile's NeMo Relay plugins and their configuration, kept by every backup, without the copies of the file a start writes beside it;
// the runtime is a download the package manager makes again, and its log goes with the profile's logs
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: nemorelayconfig.Folder, Kind: backup.State, Title: "NeMo Relay plugins"},
		{Path: nemorelayconfig.Folder + "/.*.icebath-*.toml", Kind: backup.Never}}
}
