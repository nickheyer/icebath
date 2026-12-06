package diskcleanup

import (
	"context"
	"os"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/cleanup"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type left struct {
	cleanup *cleanup.Cleanup
}

func registerUninstall(registry *uninstall.Registry, c *cleanup.Cleanup) {
	registry.Register(left{cleanup: c})
}

// Leftovers returns the temporary files the agent created in this computer's temporary folder, which disk cleanup tracks for each profile.
// Each is removed with its profile's data.
func (l left) Leftovers(_ context.Context, cfg *config.Config) []uninstall.Leftover {
	names, err := profile.Names(cfg)
	if err != nil {
		return nil
	}
	temp := fsx.Resolved(os.TempDir())
	var out []uninstall.Leftover
	for _, name := range names {
		record, err := l.cleanup.Load(cfg.In(name))
		if err != nil {
			continue
		}
		for _, entry := range record.Entries {
			if entry.Root != temp || !fsx.Lexists(entry.Path) {
				continue
			}
			out = append(out, uninstall.Leftover{Title: "Agent temporary file", Where: entry.Path, Part: uninstall.Data, Profile: name,
				Paths: []string{entry.Path}})
		}
	}
	return out
}
